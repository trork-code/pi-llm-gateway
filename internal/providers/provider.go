// Package providers はプロバイダーごとのアダプター(変換ロジック)を集約する。
// 新しいプロバイダーを足すときは、このパッケージに1ファイル追加するだけ。
package providers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
)

const (
	ProviderOpenAI      = "openai"
	ProviderAnthropic   = "anthropic"
	ProviderOllamaCloud = "ollamacloud"
	ProviderOpenRouter  = "openrouter"
	ProviderGroq        = "groq"
	ProviderNVIDIA      = "nvidia"
)

// maxUpstreamBody は上流通信で読み取る上限(32MiB)。
const maxUpstreamBody = 32 << 20

// ChatRequest はhandlerからadapterへ渡すリクエスト。
type ChatRequest struct {
	Alias         string // Piが送ってきたエイリアス(例: pi-default)
	ResolvedModel string // 実モデル名(例: claude-sonnet-4-6)
	Stream        bool
	RawBody       []byte // 元のリクエストボディ(JSON)
}

// ChatResponse は非stream時の応答(OpenAI互換JSON)。
type ChatResponse struct {
	Status int
	Body   []byte
}

// HTTPError は上流のステータス/エラーボディ(OpenAI互換JSON)をそのまま伝える。
type HTTPError struct {
	Status int
	Body   []byte
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("provider error: status=%d body=%s", e.Status, string(e.Body))
}

// StreamEvent はChatStreamのチャネル要素。Data=nil・Err≠nilで上流エラー/切断を表す
// (監査M5: 途切れたstreamを正常完了として[DONE]を送らないための契約)。
type StreamEvent struct {
	Data []byte // OpenAI互換chunkのpayload(JSON)。エラー時はnil
	Err  error  // 上流読み取りエラー(接続切断・スキャン上限超過等)。正常時nil。チャネル終端の直前に1回だけ送られる
}

// Adapter は各プロバイダーが実装すべきインターフェース。
// やることは共通: OpenAI形式を受け取り、そのプロバイダー向けに送り、結果をOpenAI形式で返す。
type Adapter interface {
	// Name はregistryのキー(models.yamlのprovider名)。
	Name() string
	// Chat は非streamのリクエストを処理する。
	Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error)
	// ChatStream はstreamのリクエストを処理し、OpenAI互換chunkpayloadを流すチャネルを返す。
	// チャネルは完了時に閉じる。"data: [DONE]"はhandler側が送るためここには含めない。
	// 上流が途切れた場合(接続切断・行のスキャン上限超過・[DONE]無しの終端)は、閉じる直前に
	// Err≠nil のイベントを1つ送る(handlerは[DONE]を送らずエラーとして扱う)。
	ChatStream(ctx context.Context, req *ChatRequest) (<-chan StreamEvent, error)
	// Close はRuntimeの破棄時に呼ぶ: 実APIキーの保護メモリ解放(mmemguard Destroy)と
	// アイドル接続の切断(監査M3: warm/reloadのたびに積増す鍵バッファの掃当)。
	// 冪等であること(複数回Closeしても安全)。
	Close() error
}

var (
	_ Adapter = (*OpenAIAdapter)(nil)
	_ Adapter = (*AnthropicAdapter)(nil)
)

// Registry はprovider名 → adapter。
type Registry struct {
	mu       sync.RWMutex
	adapters map[string]Adapter
}

func NewRegistry() *Registry {
	return &Registry{adapters: map[string]Adapter{}}
}

func (r *Registry) Register(a Adapter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.adapters[a.Name()] = a
}

func (r *Registry) Get(name string) (Adapter, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.adapters[name]
	return a, ok
}

// CloseAll は全アダプターの保護メモリとアイドル接続を解放する(Runtime破棄時に呼ぶ)。
// 途中の個別エラーは集約して返す(1つの失敗で残りを飛ばさない)。冪等。
func (r *Registry) CloseAll() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var errs []error
	for _, a := range r.adapters {
		if err := a.Close(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.Name(), err))
		}
	}
	return errors.Join(errs...)
}

// readAllLimit はrから最大limitバイト読み取る。
// 上限を超えた応答はエラー(監査L4: 切り詰めて200で返さない)。
func readAllLimit(r io.Reader, limit int64) ([]byte, error) {
	buf := make([]byte, limit+1)
	n, err := io.ReadFull(io.LimitReader(r, limit+1), buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}
	if int64(n) > limit {
		return nil, errTooLarge
	}
	out := make([]byte, n)
	copy(out, buf)
	return out, nil
}

// errTooLarge は上流応答が上限を超えた場合のエラー(監査L4: 502として返す)。
var errTooLarge = errors.New("upstream response exceeds the size limit")
