package wizard

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

// ListUpstreamModels の本体(実ネットに触らないhttptest 上の疎通)。
// TestMainスタブは askModelCatalog 経由でしか使わないため、ここは直接 ListUpstreamModels を叩く。
func TestListUpstreamModels_ParsesAndMerges(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.RawQuery {
		case "sort=most-popular":
			_, _ = w.Write([]byte(`{"data":[
				{"id":"vendor/glm-5.3","created":111},
				{"id":"paid/expensive","created":222}
			]}`))
		default:
			_, _ = w.Write([]byte(`{"data":[
				{"id":"vendor/glm-5.3","created":111},
				{"id":"vendor/gpt-oss:120b","created":999},
				{"id":"paid/expensive","created":222,"pricing":{"prompt":"0.000005"}},
				{"id":"vendor/tiny:free","created":300,"pricing":{"prompt":"0"}}
			]}`))
		}
	}))
	defer srv.Close()

	models, err := ListUpstreamModels(srv.URL, "k", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) < 2 || calls[1] != "sort=most-popular" {
		t.Fatalf("人気順クエリが投げられていない: %v", calls)
	}
	// 順序: popular(先頭5件マーク)の中では新着順 → 非popular も新着順 → ID
	if len(models) != 4 {
		t.Fatalf("models = %d, want 4", len(models))
	}
	if models[0].ID != "paid/expensive" || !models[0].Popular {
		t.Fatalf("先頭が人気&新着のexpensiveでない: %+v", models[0])
	}
	if models[1].ID != "vendor/glm-5.3" || !models[1].Popular {
		t.Fatalf("2番目が人気のglmでない: %+v", models[1])
	}
	if models[2].ID != "vendor/gpt-oss:120b" { // 非popularの新着999
		t.Fatalf("3番目が新着のgpt-ossでない: %+v", models[2])
	}
	free := models[3].ID == "vendor/tiny:free"
	if !free {
		t.Fatalf("free判定が効いていない: %+v", models)
	}
	if m := findModel(models, "vendor/tiny:free"); m == nil || !m.Free {
		t.Fatalf("tiny:free が Free=true でない")
	}
	if m := findModel(models, "paid/expensive"); m == nil || m.Free {
		t.Fatalf("有料モデルがFree=trueになっている")
	}
}

func findModel(all []UpstreamModel, id string) *UpstreamModel {
	for i := range all {
		if all[i].ID == id {
			return &all[i]
		}
	}
	return nil
}

// 非200・壊れたJSON・空一覧はエラーとして返る(呼び出し側がフォールバックする)。
func TestListUpstreamModels_ErrorsOnBadUpstream(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer bad.Close()
	if _, err := ListUpstreamModels(bad.URL, "", time.Second); err == nil {
		t.Fatal("401がエラーになっていない")
	}
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`not-json`))
	}))
	defer broken.Close()
	if _, err := ListUpstreamModels(broken.URL, "", time.Second); err == nil {
		t.Fatal("壊れたJSONがエラーになっていない")
	}
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer empty.Close()
	if _, err := ListUpstreamModels(empty.URL, "", time.Second); err == nil {
		t.Fatal("空一覧がエラーになっていない")
	}
}

// TestCatalogLive_OllamaCloud は実ネットワーク疎通の任意実行テスト。
// 実行: go test ./internal/wizard/ -run TestCatalogLive -count=1  (CIでは除外される)
func TestCatalogLive_OllamaCloud(t *testing.T) {
	if os.Getenv("CATALOG_LIVE") == "" {
		t.Skip("CATALOG_LIVE=1 でのみ実行(実ネットワークに触れる)")
	}
	models, err := ListUpstreamModels("https://ollama.com/v1", "", catalogFetchTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if len(models) == 0 {
		t.Fatal("一覧が空")
	}
	t.Logf("ollamacloud: %d models, first: %s", len(models), models[0].ID)
}

func TestCatalogLive_OpenRouter(t *testing.T) {
	if os.Getenv("CATALOG_LIVE") == "" {
		t.Skip("CATALOG_LIVE=1 でのみ実行(実ネットワークに触れる)")
	}
	p, _ := Look("openrouter")
	models, err := ListUpstreamModels(p.BaseURL, "", catalogFetchTimeout)
	if err != nil {
		t.Fatal(err)
	}
	free := 0
	for _, m := range models {
		if m.Free {
			free++
		}
	}
	if free == 0 {
		t.Fatal("openrouterの無料判定が一件も立たない")
	}
	t.Logf("openrouter: %d models, %d free, first: %s", len(models), free, models[0].ID)
}
