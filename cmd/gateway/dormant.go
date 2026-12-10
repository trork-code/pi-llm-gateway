package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/trork-code/pi-llm-gateway/internal/apierr"
	"github.com/trork-code/pi-llm-gateway/internal/audit"
	"github.com/trork-code/pi-llm-gateway/internal/auth"
	"github.com/trork-code/pi-llm-gateway/internal/handlers"
	"github.com/trork-code/pi-llm-gateway/internal/setup"
)

// ドーマントモード(design-distribution.md §8 / docs/design-batch3.md §3)。
// 常駐serveは鍵を復号せずに待ち受け(COLD)、認証付きリクエストの到達で warm(復号+Runtime構築)、
// アイドル時間の経過で Secrets.Zero() して COLD へ戻す。/healthz は warm トリガ外(常時応答)。
//
// 状態は handlers.Handlers の Runtime スナップショットで表現する:
//   - COLD: Runtime=nil(GatewayKeysは空→認証付き経路はwarmを先に通るためHTTPには現れない)
//   - WARM: Runtime≠nil(通常運用)
// Warm/Zeroはgate内のmutexで直列化(singleflight: 同時多発リクエストは待ち合流)。
// Zeroはswap後に旧Runtimeのin-flight完了を待ってから Secrets.Zero() する(§8)。

// warmBudget はcoldからのwarm(復号)に許される上限(§8: 設定項目にしない)。
const warmBudget = 10 * time.Second

// warm失敗後のバックオフ(監査M1): 指数増加(1s起点、上限30s)。
const (
	warmFailBackoffBase = 1 * time.Second
	warmFailBackoffMax  = 30 * time.Second
)

// min64 は2整数の小さい方。
func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// dormantGate はcold/warmの状態を管理する。
type dormantGate struct {
	h     *handlers.Handlers
	build func() (*handlers.Runtime, error)
	log   *slog.Logger
	audit *audit.Chain

	idle time.Duration // IDLE_ZERO_MINUTES。0=Zero化しない(常時warm)

	// coldAuth はドーマントCOLD用のキー検証器(監査M1)。
	// ハッシュだけを保持し、認証済みリクエストのみがwarmを起こす。
	// 供給源: (1) setup.json の gateway_key_hashes (起動時、NewHashVerifierFromHashes)
	// (2) 初回warm後のRuntimeから獲得(平文は保持せず即時ハッシュ化)。
	coldAuth       *auth.HashVerifier
	coldAuthSeeded atomic.Bool  // 初回warm由来のseedingが済んだか
	nextWarmAfter  atomic.Int64 // この時刻以前のリクエストは503で即帰す(バックオフ)
	warmFails      atomic.Int64 // 連続warm失敗数(バックオフの基数)

	mu       sync.Mutex   // Warm/Zeroの直列化
	inflight atomic.Int64 // 認証済みリクエストの進行数(RuntimeのZero競合防止)
	lastDone atomic.Int64 // 最後の認証済みリクエスト完了時刻(unixnano)

	cold    atomic.Bool
	stopped chan struct{}
	once    sync.Once

	// zeroWait は最後の Zero の完了(SwapRuntimeが帰還=破棄済み/タイムアウト済み)を待つ口
	// (テストの決定的同期)。Zero がこのチャネルを閉じる。
	zeroWait chan struct{}

	// warm結果の受け口(監査L5): warmBudget超過でWarmを諦めた後もゴルーチンは
	// buildを続け、完成分はここに積まれる。次のWarm/Zero(Lock下)が回収・破棄する。
	// バッファ1は同一時点に遅延分1つしか存在しない(LockでWarm/Zeroが直列化)ため十分。
	pendingCh chan warmBuild
}

// auditNext は監査エントリの追加(ゲート保持のチェーン。nil時は空ID)。
func (g *dormantGate) auditNext(fields map[string]string) string {
	if g.audit == nil {
		return ""
	}
	return g.audit.Next(fields)
}

// warmBuild は遅延完成したwarm結果(Warm関数内のローカル型と同一形状)。
type warmBuild struct {
	rt  *handlers.Runtime
	err error
	gen uint64
}

// zeroDrainTimeout はZero時のin-flight待ち上限(長時間streamの強制切断はしない)。
const zeroDrainTimeout = 30 * time.Second

func newDormantGate(h *handlers.Handlers, build func() (*handlers.Runtime, error), log *slog.Logger, chain *audit.Chain, idle time.Duration, coldKeyHashes []string) *dormantGate {
	g := &dormantGate{h: h, build: build, log: log, audit: chain, idle: idle, stopped: make(chan struct{}),
		zeroWait: make(chan struct{}), pendingCh: make(chan warmBuild, 1),
		coldAuth: auth.NewHashVerifierFromHashes(coldKeyHashes)}
	g.cold.Store(true)
	return g
}

// stop ループを止める(テスト/シャットダウン用)。
func (g *dormantGate) stop() { g.once.Do(func() { close(g.stopped) }) }

// Warm はCOLDなら鍵を復号してRuntimeを構築しswapする(WARM)。直列化のため同時呼び出しは待ち合流する。
// budget(10s)超過はfail-closed(ctxを待たず独自タイムアウト: piのHTTPタイムアウトより十分短く抑える)。
func (g *dormantGate) Warm() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.cold.Load() {
		return nil
	}
	start := time.Now()
	// pendingCh は遅延完了の受け口(監査L5): 前回のタイムアウトで放置された
	// ゴルーチンが完成分を積む。ここでの受け取り順は「(あれば)遅延分」→「今回分」。
	ch := g.pendingCh
	go func() {
		rt, err := g.build()
		ch <- warmBuild{rt: rt, err: err}
	}()
	var rt *handlers.Runtime
	var r warmBuild
	timedOut := false
	select {
	case r = <-ch:
	case <-time.After(warmBudget):
		// タイムアウト: ゴルーチンはbuildを続け、結果は共有chに積まれる。
		// 次回Warm/Zeroが回収・破棄する。ここで鍵を消さない(gen識別が不能のため)。
		timedOut = true
	}
	if timedOut {
		return fmt.Errorf("warmが%s以内に完了しませんでした(fail-closed)", warmBudget)
	}
	_ = r
	if r.err != nil {
		return fmt.Errorf("coldからのwarm(鍵復号)に失敗しました: %w", r.err)
	}
	rt = r.rt
	g.h.SwapRuntime(rt, 0)
	g.cold.Store(false)
	g.lastDone.Store(time.Now().UnixNano())
	// 監査M1: 初回warm後に検証器を獲得する(setup.jsonにハッシュが無い環境の
	// フォールバック)。平文は保持せず即ハッシュ化。setup.json由来の集合が既に
	// ある場合(NonEmpty)は上書きしない(reloadが差し替える)。
	if g.coldAuth.Empty() && len(rt.GatewayKeys) > 0 {
		g.coldAuth.Set(rt.GatewayKeys)
	}
	dur := time.Since(start).Milliseconds()
	if g.log != nil {
		g.log.Info("dormant_warm", "duration_ms", dur)
	}
	if g.audit != nil {
		_ = g.audit.Next(map[string]string{"route": "dormant_warm", "duration_ms": fmt.Sprint(dur)})
	}
	return nil
}

// collectPending はタイムアウトしたwarmの遅延結果を回収して破棄する(L5)。
// Warm/Zero の開始時(Lock下)に呼ぶ。結果が届いていない場合は何もしない
// (次回の Warm/Zero で再試行される)。
func (g *dormantGate) collectPending() {
	select {
	case r := <-g.pendingCh:
		// 遅れて完成したRuntimeを破棄(鍵もバッファも)。
		if r.rt != nil {
			disposeHandlersRuntime(g.h, r.rt)
		}
	default:
		// 未完成: 次回のWarm/Zeroで再試行
	}
}

// disposeHandlersRuntime はハンドラ外で保持されたRuntimeの破棄(鍵+バッファ)。
func disposeHandlersRuntime(h *handlers.Handlers, rt *handlers.Runtime) {
	if rt == nil {
		return
	}
	if rt.Secrets != nil {
		rt.Secrets.Zero()
	}
	if rt.Registry != nil {
		_ = rt.Registry.CloseAll()
	}
	_ = h // 将来のログ用
}

// authAndWarm は認証済みリクエストのみをwarmに通す(監査M1の核)。
// 戻り値 false の場合は応答済み(クライアントへは書き込み済み)で呼び出し側は中断する。
func (g *dormantGate) authAndWarm(w http.ResponseWriter, r *http.Request) bool {
	// バックオフ(監査M1): 失敗直後のwarmは即諦める(未認証プロセス起動増幅の絞り)
	if now := time.Now().UnixNano(); g.nextWarmAfter.Load() > now {
		waitMs := (g.nextWarmAfter.Load() - now) / int64(time.Millisecond)
		w.Header().Set("Retry-After", strconv.FormatInt((waitMs/1000)+1, 10))
		apierr.Write(w, http.StatusServiceUnavailable,
			"gateway is warming up, try again shortly", "internal_error", "warming_unavailable")
		return false
	}
	if err := g.Warm(); err != nil {
		// 監査M1: 内部エラー(identityファイルパス・シークレットマネージャのstderr等)
		// をクライアントへ返さない。詳細はログのみ、クライアントへは一般文。
		if g.log != nil {
			g.log.Error("warm(鍵復号)に失敗しました", "error", err,
				"audit_id", g.auditNext(map[string]string{"route": "warm_failed"}))
		}
		// 指数バックオフ: 連続失敗数に応じ 1s→2s→4s→… 最大30s
		fails := g.warmFails.Add(1)
		wait := warmFailBackoffBase << min64(fails-1, 5)
		if wait > warmFailBackoffMax {
			wait = warmFailBackoffMax
		}
		g.nextWarmAfter.Store(time.Now().UnixNano() + int64(wait))
		w.Header().Set("Retry-After", strconv.FormatInt(int64(wait/time.Second)+1, 10))
		apierr.Write(w, http.StatusServiceUnavailable,
			"gateway is warming up, try again shortly", "internal_error", "warming_unavailable")
		return false
	}
	g.warmFails.Store(0) // 成功でリセット
	return true
}

// middleware は認証グループの先頭に差すwarmゲート。
// 監査M1の設計:
//   - COLD + 検証器あり(setup.jsonのハッシュ/初回warm後に獲得): ハッシュ照合。
//     一致したリクエストのみwarm(復号)に進む。無認証/不一致は401(warm発火なし)。
//   - COLD + 検証器なし(古い環境・手動構成): 従来動作(warm→認証)へフォールバック。
//     初回warm後に検証器が獲得され、以後のCOLDでは塞がる。起動時に警告済み。
//   - WARM: 通常どおりauthミドルウェアが鍵照合する(gateはinflight管理のみ)。
//   - warm失敗は一律一般文の503(Retry-After付き)+指数バックオフ(詳細はログのみ)。
func (g *dormantGate) middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !g.cold.Load() {
				// WARM: 通常経路(inflight管理だけ行う)
				g.inflight.Add(1)
				defer func() {
					if v := g.inflight.Add(-1); v == 0 {
						g.lastDone.Store(time.Now().UnixNano())
					}
				}()
				next.ServeHTTP(w, r)
				return
			}
			if g.coldAuth.Empty() {
				// フォールバック(検証器なし): 従来動作(warm→auth)
				if err := g.Warm(); err != nil {
					g.rejectWarm(w)
					return
				}
				g.inflight.Add(1)
				defer func() {
					if v := g.inflight.Add(-1); v == 0 {
						g.lastDone.Store(time.Now().UnixNano())
					}
				}()
				next.ServeHTTP(w, r)
				return
			}
			// COLD認証: ハッシュ照合 → 一致のみwarmへ(監査M1の核)
			presented := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !g.coldAuth.Match(presented) {
				apierr.Write(w, http.StatusUnauthorized,
					"認証に失敗しました(gatewayキーが不正です)", "authentication_error", "invalid_api_key")
				return
			}
			if err := g.Warm(); err != nil {
				g.rejectWarm(w)
				return
			}
			// warm成功: presented は検証器で照合済み。Runtimeの鍵との二重照合は省略
			// (バックオフ中のraceで鍵が変わっても、次のリクエストからauth側で照合する)。
			g.inflight.Add(1)
			defer func() {
				if v := g.inflight.Add(-1); v == 0 {
					g.lastDone.Store(time.Now().UnixNano())
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// rejectWarm はwarm失敗を一般化された503で返す(詳細はログのみ、クライアントへは一般文)。
// 指数バックオフを進めて以後の試行を抑制する。
func (g *dormantGate) rejectWarm(w http.ResponseWriter) {
	if g.log != nil {
		g.log.Error("warm(鍵復号)に失敗しました",
			"audit_id", g.auditNext(map[string]string{"route": "warm_failed"}))
	}
	fails := g.warmFails.Add(1)
	wait := warmFailBackoffBase << min64(fails-1, 5)
	if wait > warmFailBackoffMax {
		wait = warmFailBackoffMax
	}
	g.nextWarmAfter.Store(time.Now().UnixNano() + int64(wait))
	w.Header().Set("Retry-After", strconv.FormatInt(int64(wait/time.Second)+1, 10))
	apierr.Write(w, http.StatusServiceUnavailable,
		"gateway is warming up, try again shortly", "internal_error", "warming_unavailable")
}

// StartIdleZero はアイドル監視ループを起動する(idle<=0なら何もしない)。
func (g *dormantGate) StartIdleZero(tick time.Duration) {
	if g.idle <= 0 {
		return
	}
	if tick <= 0 {
		tick = time.Second
	}
	go func() {
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-g.stopped:
				return
			case <-t.C:
			}
			if g.cold.Load() || g.lastDone.Load() == 0 {
				continue
			}
			if time.Since(time.Unix(0, g.lastDone.Load())) < g.idle {
				continue
			}
			g.Zero()
		}
	}()
}

// Zero はRuntimeをCOLDへ戻し、進行中リクエストの完了を待ってから旧Secretsと
// アダプターの鍵バッファを破棄する(監査M2/M3: 3秒capの廃止。
// Handlers.SwapRuntime が in-flight ドレインを内部で行い、破棄も行う)。
func (g *dormantGate) Zero() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.cold.Load() {
		return
	}
	g.collectPending()
	// SwapRuntime(nil) は in-flight の完了を待ってから旧Runtimeを破棄する。
	// in-flightはmiddlewareのRLockでRuntimeを保持するため、ドレイン完了保証は
	// Handlers側が持つ(タイムアウト時は諦めてログに出す=ベストエフォート)。
	g.h.SwapRuntime(nil, zeroDrainTimeout)
	g.cold.Store(true)
	if g.log != nil {
		g.log.Info("dormant_zero", "idle_seconds", int(g.idle.Seconds()))
	}
	if g.audit != nil {
		_ = g.audit.Next(map[string]string{"route": "dormant_zero"})
	}
	// waitZero用の完了マーク(Swapが帰ってきた時点で破棄済み/タイムアウト済み)。
	// Zeroは複数回呼ばれ得るため毎回新しいチャネルを置く(前回分は既に閉じられている)。
	g.zeroWait = make(chan struct{})
	close(g.zeroWait)
}

// waitZero は直近の Zero の完了(SwapRuntime帰還=ドレイン済み/タイムアウト済み)を待つ
// (テスト用の決定的同期)。Zeroが1度も呼ばれていない場合はfalse。
func (g *dormantGate) waitZero(timeout time.Duration) bool {
	select {
	case <-g.zeroWait:
		return true
	case <-time.After(timeout):
		return false
	}
}

// serveDormantOverride はserveフラグ(--dormant/--no-dormant)による上書き(design-batch3.md §3注記)。
// 0=上書きなし / 1=--dormant(強制dormant) / -1=--no-dormant(強制通常ロード)。フラグが最優先。
var serveDormantOverride int8

func dormantFromConfig(state *setup.State, log *slog.Logger) bool {
	switch serveDormantOverride {
	case 1:
		return true
	case -1:
		return false
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GATEWAY_DORMANT"))) {
	case "1", "true", "on", "yes":
		return true
	case "0", "false", "off", "no":
		return false
	}
	return state != nil && strings.EqualFold(state.Startup, "resident")
}

// resolveIdleZero はIDLE_ZERO_MINUTES(env)を解釈する。既定30分、0=無効。
// テスト/検収のため10進小数(例: 0.001=0.06秒)を許可する。
func resolveIdleZero(log *slog.Logger) time.Duration {
	v := strings.TrimSpace(os.Getenv("IDLE_ZERO_MINUTES"))
	if v == "" {
		return 30 * time.Minute
	}
	var mins float64
	if _, err := fmt.Sscanf(v, "%g", &mins); err != nil || mins < 0 {
		if log != nil {
			log.Warn("IDLE_ZERO_MINUTESの解釈に失敗したため既定(30)を使います", "value", v)
		}
		return 30 * time.Minute
	}
	return time.Duration(mins * float64(time.Minute))
}

// identityNeedsPassphrase はpassphrase保護されたidentityを簡易検知する。
// §8: passphrase付きidentity(対話入力が必要)はドーマント不適合=通常ロードへフォールバックする。
// 判定は file/env 由来の中身が素のage identity(AGE-SECRET-KEY-)として読めるかのみ。
// CMD由来は実行がwarm時のため判定不可=適合扱い。
func identityNeedsPassphrase(ident identitySource) bool {
	switch ident.kind {
	case "file":
		b, err := os.ReadFile(ident.file)
		if err != nil {
			return false // 読めない場合は後段(warm時)のエラーに任せる
		}
		return !strings.Contains(string(b), "AGE-SECRET-KEY-") // armor化identityも誤検知される(安全側の不適合)
	case "env":
		return !strings.Contains(ident.inline, "AGE-SECRET-KEY-")
	default:
		return false // CMD由来はwarm時に実行されるため判定不可(適合扱い)
	}
}
