package providers

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/awnumar/memguard"
)

// AnthropicAdapter はAnthropic Messages API用アダプター。
//
// TODO(ロードマップstep4): ここにOpenAI → Anthropic(/v1/messages)の
// リクエスト変換と、応答(chunk含む)のOpenAI形式への逆変換を実装する。
// 実装後はconfig/models.yamlのprovider差し替えだけで切り替わる。
type AnthropicAdapter struct {
	BaseURL string
	key     *memguard.LockedBuffer // 実APIキー(mlock保護)
	HTTP    *http.Client
}

func NewAnthropic(baseURL, apiKey string) *AnthropicAdapter {
	return &AnthropicAdapter{BaseURL: baseURL, key: sealKey(apiKey), HTTP: guardedHTTPClient()}
}

func (a *AnthropicAdapter) Name() string { return ProviderAnthropic }

func (a *AnthropicAdapter) Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
	return nil, notImplemented()
}

func (a *AnthropicAdapter) ChatStream(ctx context.Context, req *ChatRequest) (<-chan StreamEvent, error) {
	return nil, notImplemented()
}

// Close は実APIキーの解放(スタブでもkeyは保持しているため冪等でDestroy)。
func (a *AnthropicAdapter) Close() error {
	if a.key != nil && a.key.IsAlive() {
		a.key.Destroy()
	}
	return nil
}

func notImplemented() *HTTPError {
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"message": "anthropic adapter is not implemented yet (roadmap step 4)",
			"type":    "invalid_request_error",
			"code":    "not_implemented",
		},
	})
	return &HTTPError{Status: http.StatusNotImplemented, Body: body}
}
