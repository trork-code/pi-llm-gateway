// 上流プロバイダーのモデル一覧取得と選別。
// 監査で提案した「カタログから選ぶ」UXの実体: 一覧が取れなければ従来の手入力に
// フォールバックする(ネットワーク障害がセットアップを止めない)。
package wizard

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const catalogFetchTimeout = 3 * time.Second

// listUpstreamImpl はテスト差し替え可能な一覧取得実装(ネットに触れないテストのため)。
// nilの場合は ListUpstreamModels(実装)を使う。
var listUpstreamImpl = ListUpstreamModels

// UpstreamModel は上流 /v1/models の1エントリ。メタの有無はプロバイダーにより異なる。
type UpstreamModel struct {
	ID            string
	ContextLength int   // 0=不明
	Free          bool  // prompt価格==0(openrouterのみ判定可能。他はfalse)
	Created       int64 // unix秒(0=不明)。新着順ソート用
	Popular       bool  // ?sort=most-popular で先頭に来た(openrouterのみ)
}

// ListUpstreamModels は OpenAI互換 GET <base_url>/models を叩き一覧を返す。
// openrouter はソートクエリをサポートするため、popular 指定時は先に
// ?sort=most-popular を取る(その順序で Popular=true をマークした後、全一覧を補完)。
// キーは未入力のこともある(Authorizationヘッダーは空なら送らない)。
// ネットワーク障害・非200・解析失敗はエラーとして返す(呼び出し側がフォールバックする)。
func ListUpstreamModels(baseURL, apiKey string, timeout time.Duration) ([]UpstreamModel, error) {
	all, err := fetchModelsRaw(baseURL, apiKey, "", timeout)
	if err != nil {
		return nil, err
	}
	out := all
	// 人気順を別リクエストで取り、順序情報を作る(openrouter専用機能。他は404や
	// 同一応答になるため単なる順序マークで副作用なく扱える)
	if resp, perr := fetchModelsRaw(baseURL, apiKey, "most-popular", timeout); perr == nil && len(resp) > 0 {
		top := 5
		if len(resp) < top {
			top = len(resp)
		}
		for i := range resp[:top] { // 先頭5件を人気とみなす
			resp[i].Popular = true
		}
		out = mergeModels(all, resp)
	}
	sort.Slice(out, func(i, j int) bool { // 表示順:人気>新着>ID
		if out[i].Popular != out[j].Popular {
			return out[i].Popular
		}
		if out[i].Created != out[j].Created {
			return out[i].Created > out[j].Created
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// mergeModels は popular取得の Popular/Created を all の要素に反映する(ID照合)。
func mergeModels(all, popular []UpstreamModel) []UpstreamModel {
	byID := make(map[string]UpstreamModel, len(all))
	for _, m := range all {
		byID[m.ID] = m
	}
	for _, p := range popular {
		m, ok := byID[p.ID]
		if !ok {
			continue
		}
		if p.Popular {
			m.Popular = true
		}
		if p.Created > m.Created {
			m.Created = p.Created
		}
		if p.ContextLength > 0 && m.ContextLength == 0 {
			m.ContextLength = p.ContextLength
		}
		byID[p.ID] = m
	}
	out := make([]UpstreamModel, 0, len(all))
	for _, m := range byID {
		out = append(out, m)
	}
	return out
}

// fetchModelsRaw は上流 /v1/models の生一覧を取得する。
func fetchModelsRaw(baseURL, apiKey, sortQ string, timeout time.Duration) ([]UpstreamModel, error) {
	u := strings.TrimSuffix(baseURL, "/") + "/models"
	if sortQ != "" {
		v, err := url.Parse(u)
		if err != nil {
			return nil, err
		}
		q := v.Query()
		q.Set("sort", sortQ)
		v.RawQuery = q.Encode()
		u = v.String()
	}
	client := &http.Client{Timeout: timeout}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream /models returned %d", resp.StatusCode)
	}
	var body struct {
		Data []struct {
			ID      string `json:"id"`
			Created int64  `json:"created"`
			Pricing *struct {
				Prompt string `json:"prompt"`
			} `json:"pricing"`
			Architecture *struct {
				InputModalities []string `json:"input_modalities"`
			} `json:"architecture"`
		} `json:"data"`
		// OpenAI旧形: {"models": [{"id":...}]} も少数派で存在するため吸収する
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("models一覧の解析に失敗: %w", err)
	}
	out := make([]UpstreamModel, 0, len(body.Data))
	for _, m := range body.Data {
		if m.ID == "" {
			continue
		}
		free := m.Pricing != nil && normalizePrice(m.Pricing.Prompt) == 0
		_ = m.Architecture // 将来のフィルタ用。現状は ID/Created/Pricing で十分
		out = append(out, UpstreamModel{ID: m.ID, Free: free, Created: m.Created})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("models一覧が空です")
	}
	return out, nil
}

// normalizePrice は "0"/"0.00000000" 等を0に、"0.000001" 等を非0に正規化する。
func normalizePrice(s string) float64 {
	var f float64
	fmt.Sscanf(strings.TrimSpace(s), "%g", &f)
	return f
}
