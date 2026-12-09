// Package handlers は/v1/chat/completionsと/v1/modelsのエンドポイント処理。
package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/trork-code/pi-llm-gateway/internal/apierr"
	"github.com/trork-code/pi-llm-gateway/internal/audit"
	"github.com/trork-code/pi-llm-gateway/internal/config"
	"github.com/trork-code/pi-llm-gateway/internal/providers"
	"github.com/trork-code/pi-llm-gateway/internal/secrets"
	"github.com/trork-code/pi-llm-gateway/internal/sse"
)

const maxBodyBytes = 10 << 20 // 10MiB

// Runtime はリクエスト処理に使う不変スナップショット。
// 鍵とconfigの再読み込み(ホットリロード)時は丸ごと差し替える。
type Runtime struct {
	Config      *config.Config
	Registry    *providers.Registry
	Secrets     *secrets.Secrets // 再読み込み時に旧鍵をゼロ化するため保持
	GatewayKeys []string
	refs        atomic.Int64 // 進行中リクエストの参照数(監査M2)。破棄は0を待つ
}

// runtimeSession は1リクエストの処理期間中、Runtimeの生存を保証するRAII。
// acquire(refs++) → 処理(RT参照可) → release(refs--)。管理系の破棄は refs==0 のみ
// 行われる(監査M2: TOCTOU/未同期書込みの排除)。
type runtimeSession struct {
	h  *Handlers
	rt *Runtime
}

// Handlers はリクエスト処理とRuntime差し替えを調停する。
type Handlers struct {
	// rtMu / rt: 管理系(SwapRuntime)が差し替える不変Runtime。
	//   - リクエスト系は acquire() で rtMu 下の rt を取り refs を+1し、release で-1。
	//   - 管理系は rtMu 下で差し替え、旧 refs を5ms tick・上限timeoutで待つ(M2/M3)。
	//   - rtGen は世代(Warmの遅延完了と組み合わせるための識別)。
	rtMu    sync.Mutex
	rt      *Runtime
	rtGen   uint64
	Audit   *audit.Chain
	Log     *slog.Logger
	started time.Time // /healthzのuptime表示用
}

// New は初期Runtimeと監査チェーンでhandler群を作る(auditはnil可でその際はチェーンなし)。
func New(rt *Runtime, log *slog.Logger, auditChain *audit.Chain) *Handlers {
	return &Handlers{rt: rt, Audit: auditChain, Log: log, started: time.Now()}
}

// acquire はリクエスト処理の先頭で呼ぶ: rtMu 下で現行Runtimeを取り refs を+1する。
// COLD(Runtime=nil)では rt=nil のセッションを返す(healthz等は安全に空を返す)。
func (h *Handlers) acquire() runtimeSession {
	h.rtMu.Lock()
	rt := h.rt
	if rt != nil {
		rt.refs.Add(1)
	}
	h.rtMu.Unlock()
	return runtimeSession{h: h, rt: rt}
}

// release は処理完了時に呼ぶ(refsを-1)。deferrable。nilセッションはno-op。
func (s *runtimeSession) release() {
	if s == nil || s.h == nil {
		return
	}
	if s.rt != nil {
		s.rt.refs.Add(-1)
	}
	s.h = nil
	s.rt = nil
}

// Release は手動リリース(deferのスコープを跨ぐ管理経路用)。releaseと同一。冪等。
func (s *runtimeSession) Release() { s.release() }

// RuntimeOrNil はセッション内のRuntime(スナップショット)を返す。COLDならnil。
func (s *runtimeSession) RuntimeOrNil() *Runtime {
	if s == nil {
		return nil
	}
	return s.rt
}

// must はRuntimeが必ず存在する前提の経路用(非dormantのbuild直後など)。nilならpanic。
func (s *runtimeSession) must() *Runtime {
	rt := s.RuntimeOrNil()
	if rt == nil {
		panic("runtimeが未初期化です")
	}
	return rt
}

// auditNext は監査エントリをチェーンに追加しIDを返す(チェーン未設定時は空)。
func (h *Handlers) auditNext(fields map[string]string) string {
	if h.Audit == nil {
		return ""
	}
	return h.Audit.Next(fields)
}

// SwapRuntime は鍵・configを新しいスナップショットへ差し替え、旧Runtimeを破棄する。
// 進行中リクエスト(refs)が尽きるのを最大 timeout 待ってから(監査M2: TOCTOU解消)、
// 旧Runtimeの鍵/バッファを解放する(監査M3: Close)。timeout<=0は10秒。
// タイムアウト時は諦めてログに出す(鍵Zeroは次回のZero/停止で再試行ベストエフォート)。
func (h *Handlers) SwapRuntime(rt *Runtime, timeout time.Duration) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	h.rtMu.Lock()
	old := h.rt
	h.rt = rt
	h.rtGen++ // 世代を進める: 遅れて届いたWarm結果を捨てる印(監査L5)
	h.rtMu.Unlock()
	if old == nil {
		return
	}
	dl := time.NewTimer(timeout)
	defer dl.Stop()
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	for {
		if old.refs.Load() == 0 {
			disposeRuntime(old, h.Log)
			return
		}
		select {
		case <-tick.C:
		case <-dl.C:
			if h.Log != nil {
				h.Log.Warn("runtime差し替え: 進行中リクエストが完了せず鍵解放を遅延します(ベストエフォート)",
					"timeout", timeout.String(), "inflight", old.refs.Load())
			}
			return
		}
	}
}

// disposeRuntime はRuntimeの鍵/バッファをゼロ化・解放する(ベストエフォート)。
func disposeRuntime(rt *Runtime, log *slog.Logger) {
	if rt == nil {
		return
	}
	// ZeroはSecrets自身のmutexで読み出しと同期済み(監査Step0)
	if rt.Secrets != nil {
		rt.Secrets.Zero()
	}
	if rt.Registry != nil {
		if err := rt.Registry.CloseAll(); err != nil && log != nil {
			log.Warn("runtime破棄: アダプター解放でエラー", "error", err)
		}
	}
}

// Current は現在のRuntimeを返す(旧鍵のゼロ化など、main側の管理用)。
// Runtimeが存在することを呼び出し側が保証している場合(非dormantでのbuild直後など)のみ使う。
// 返したRuntimeを使い続けるには refs を取ること(observeSessionを推奨)。破棄を伴う
// 操作には使わない(SwapRuntimeを使う)。
func (h *Handlers) Current() *Runtime {
	h.rtMu.Lock()
	defer h.rtMu.Unlock()
	if h.rt == nil {
		panic("runtimeが未初期化です")
	}
	return h.rt
}

// ObserveSession は観測用のセッション(acquireと同じrefs取得)。
// Main側の「実行状態を確認してSecretsをZeroする」等、処理完了までRuntime生存が
// 必要な管理経路に使う(監査H1/M2)。呼び出し側はrefsを必ず戻すこと(手動refs.Add(-1))。
func (h *Handlers) ObserveSession() runtimeSession { return h.acquire() }

// Load は nil セーフなRuntime取得(一時的な観測)。ドーマントCOLD(Runtime未初期化/
// idle-zero済み)では nil を返す。※この場限りの読み取りであり、返したRuntimeの
// 生存は保証されない(使い続けるにはobserveSession)。破棄・差し替えにはSwapRuntime。
func (h *Handlers) Load() *Runtime {
	h.rtMu.Lock()
	defer h.rtMu.Unlock()
	return h.rt
}

// GatewayKeys は現在のgatewayキー一覧(authミドルウェア用)。
// 値はコピーするため(セッション外での安全な読み取り)、refsは不要。
// COLD(未初期化)では空を返す(ミドルウェアはwarmを先に通るためHTTPには現れない)。
func (h *Handlers) GatewayKeys() []string {
	h.rtMu.Lock()
	defer h.rtMu.Unlock()
	if h.rt == nil {
		return nil
	}
	out := make([]string, len(h.rt.GatewayKeys))
	copy(out, h.rt.GatewayKeys)
	return out
}

// ChatCompletions は POST /v1/chat/completions の本体。
func (h *Handlers) ChatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	w = sw
	var (
		alias        string
		providerName string
		realModel    string
		streaming    bool
	)
	defer func() {
		// 監査方針(§9): リクエスト内容(メッセージ等)はログしない。モデル・成否・所要時間のみ
		h.Log.Info("chat_completions",
			"alias", alias,
			"provider", providerName,
			"model", realModel,
			"stream", streaming,
			"status", sw.status,
			"duration_ms", time.Since(start).Milliseconds(),
			"audit_id", h.auditNext(map[string]string{
				"route":       "chat_completions",
				"alias":       alias,
				"provider":    providerName,
				"model":       realModel,
				"stream":      strconv.FormatBool(streaming),
				"status":      strconv.Itoa(sw.status),
				"duration_ms": strconv.FormatInt(time.Since(start).Milliseconds(), 10),
			}),
		)
	}()
	// リクエスト期間中Runtimeの生存を保証(acquire→release)。
	// 監査M2: warm確認→Zero競合のTOCTOUをRLockの保持で塞ぐ。
	sess := h.acquire()
	defer sess.release()
	rt := sess.must()

	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		apierr.Write(w, http.StatusBadRequest,
			"リクエストボディの読み込みに失敗しました", "invalid_request_error", nil)
		return
	}

	var in struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(raw, &in); err != nil || strings.TrimSpace(in.Model) == "" {
		apierr.Write(w, http.StatusBadRequest,
			"model は必須です(ボディはOpenAI形式のJSONである必要があります)", "invalid_request_error", nil)
		return
	}

	// model resolver: リクエストのmodel id → (provider名, 実モデル名)。
	// 新規約: id=実モデル名(pu側)。旧エイリアスキーも従来通り受理
	mc, ok := rt.Config.ResolveRequest(in.Model)
	if !ok {
		apierr.Write(w, http.StatusBadRequest,
			fmt.Sprintf("unknown model: %q", in.Model), "invalid_request_error", "model_not_found")
		return
	}
	alias = in.Model
	providerName = mc.Provider
	realModel = mc.Model
	streaming = in.Stream

	// providers registry からadapterを取り出す
	ad, ok := rt.Registry.Get(mc.Provider)
	if !ok {
		// config検証済みなので通常起きない
		apierr.Write(w, http.StatusInternalServerError,
			fmt.Sprintf("provider %q is not registered", mc.Provider), "api_error", nil)
		return
	}

	req := &providers.ChatRequest{
		Alias:         in.Model,
		ResolvedModel: mc.Model,
		Stream:        in.Stream,
		RawBody:       raw,
	}
	if in.Stream {
		h.streamChat(w, r, ad, req)
		return
	}

	// 非stream: レスポンスを最後まで受け取ってから1回で返す
	resp, err := ad.Chat(r.Context(), req)
	if err != nil {
		h.writeAdapterError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Body)
}

// streamChat はchunkを受け取るたびに data: {...}\n\n として書き出し、最後に data: [DONE]\n\n を送る。
// 上流エラーイベント(Sc.Err()/接続切断/途中終端)が届いた場合は[DONE]を送らず、
// OpenAI互換のerrorイベントで打ち切り、ログに残す(監査M5: 途切れを正常扱いしない)。
func (h *Handlers) streamChat(w http.ResponseWriter, r *http.Request, ad providers.Adapter, req *providers.ChatRequest) {
	events, err := ad.ChatStream(r.Context(), req)
	if err != nil {
		h.writeAdapterError(w, err)
		return
	}
	fl, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	for ev := range events {
		if ev.Err != nil {
			// 上流の異常終端。クライアントへはOpenAI互換形のerrorイベント、
			// ログへは詳細(監査M5: 応答を200完了として記録しない)。
			h.Log.Error("上流ストリームが異常終了しました", "error", ev.Err,
				"alias", req.Alias, "provider", ad.Name(), "model", req.ResolvedModel,
				"audit_id", h.auditNext(map[string]string{
					"route": "chat_completions_stream_error", "alias": req.Alias,
					"provider": ad.Name(), "model": req.ResolvedModel,
					"stream": "true",
				}))
			payload, merr := json.Marshal(map[string]any{
				"error": map[string]any{
					"message": "upstream stream failed (truncated response)",
					"type":    "api_error",
					"code":    "upstream_stream_interrupted",
				},
			})
			if merr == nil {
				_ = sse.WriteChunk(w, fl, payload)
			}
			return // [DONE]は送らない
		}
		if err := sse.WriteChunk(w, fl, ev.Data); err != nil {
			// 書き込み失敗=クライアント切断とみなす。r.Context()経由で上流へのリクエストも中断される
			h.Log.Info("chunkの書き込みに失敗しました(クライアント切断)", "error", err)
			return
		}
		if r.Context().Err() != nil {
			return
		}
	}
	if err := sse.WriteDone(w, fl); err != nil {
		h.Log.Info("完了シグナルの書き込みに失敗しました", "error", err)
	}
}

// writeAdapterError はadapter/上流エラーをOpenAI互換形でクライアントへ返す。
func (h *Handlers) writeAdapterError(w http.ResponseWriter, err error) {
	var herr *providers.HTTPError
	if errors.As(err, &herr) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(herr.Status)
		_, _ = w.Write(herr.Body)
		return
	}
	h.Log.Error("上流プロバイダー呼び出しに失敗しました", "error", err)
	apierr.Write(w, http.StatusBadGateway, "upstream provider request failed", "api_error", nil)
}

// Models は GET /v1/models — エイリアス一覧をOpenAI互換形式で返す。
func (h *Handlers) Models(w http.ResponseWriter, r *http.Request) {
	sess := h.acquire()
	defer sess.release()
	rt := sess.must()
	aliases := make([]string, 0, len(rt.Config.Models))
	for alias := range rt.Config.Models {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)

	now := time.Now().Unix()
	data := make([]modelEntry, 0, len(aliases))
	for _, alias := range aliases {
		data = append(data, modelEntry{
			ID:      alias,
			Object:  "model",
			Created: now,
			OwnedBy: rt.Config.Models[alias].Provider,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(modelsResponse{Object: "list", Data: data})
}

type modelEntry struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

type modelsResponse struct {
	Object string       `json:"object"`
	Data   []modelEntry `json:"data"`
}
