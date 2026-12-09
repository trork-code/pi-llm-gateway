package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewOpenAICompat_Name(t *testing.T) {
	a := NewOpenAICompat("ollamacloud", "https://example.com/v1", "key")
	if a.Name() != "ollamacloud" {
		t.Fatalf("Name() = %q, want ollamacloud", a.Name())
	}
	reg := NewRegistry()
	reg.Register(a)
	if _, ok := reg.Get("ollamacloud"); !ok {
		t.Fatal("registry に ollamacloud が登録されていません")
	}
	if _, ok := reg.Get("openai"); ok {
		t.Fatal("openai は登録されていないはずです")
	}
}

func TestOllamaCloudAdapter_Registered(t *testing.T) {
	a := NewOllamaCloud("https://ollama.com/v1", "key")
	if a.Name() != ProviderOllamaCloud {
		t.Fatalf("Name() = %q, want %q", a.Name(), ProviderOllamaCloud)
	}
	reg := NewRegistry()
	reg.Register(a)
	got, ok := reg.Get(ProviderOllamaCloud)
	if !ok {
		t.Fatal("registry に ollamacloud が登録されていません")
	}
	if got.Name() != ProviderOllamaCloud {
		t.Fatalf("registry から取り出したadapterの名前 = %q", got.Name())
	}
}

func TestOpenAIAdapter_RewriteBody(t *testing.T) {
	a := NewOpenAI("https://example.com/v1", "k")
	out, err := a.rewriteBody(&ChatRequest{
		ResolvedModel: "gpt-oss:120b",
		RawBody:       []byte(`{"model":"pi-ollama","messages":[]}`),
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if m["model"] != "gpt-oss:120b" || m["stream"] != true {
		t.Fatalf("m = %v", m)
	}
}

func TestOpenAIAdapter_ChatPassthrough(t *testing.T) {
	var gotPath, gotAuth, gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m, _ := body["model"].(string)
		gotModel = m
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"1","object":"chat.completion"}`)
	}))
	defer srv.Close()

	a := NewOpenAI(srv.URL, "test-key")
	resp, err := a.Chat(context.Background(), &ChatRequest{
		Alias:         "pi-fast",
		ResolvedModel: "gpt-4.1-mini",
		RawBody:       []byte(`{"model":"pi-fast","stream":false}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/chat/completions" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer test-key" {
		t.Fatalf("auth = %q", gotAuth)
	}
	if gotModel != "gpt-4.1-mini" {
		t.Fatalf("model = %q", gotModel)
	}
	if !strings.Contains(string(resp.Body), "chat.completion") {
		t.Fatalf("body = %q", resp.Body)
	}
}

func TestOpenAIAdapter_ChatStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"1\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"2\"}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	a := NewOpenAI(srv.URL, "test-key")
	ch, err := a.ChatStream(context.Background(), &ChatRequest{
		Alias:         "pi-fast",
		ResolvedModel: "gpt-4.1-mini",
		RawBody:       []byte(`{"model":"pi-fast","stream":true}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for ev := range ch {
		if ev.Err != nil {
			t.Fatalf("unexpected stream error: %v", ev.Err)
		}
		got = append(got, string(ev.Data))
	}
	if len(got) != 2 {
		t.Fatalf("chunks = %v", got)
	}
	if !strings.Contains(got[0], "\"id\":\"1\"") {
		t.Fatalf("chunk0 = %q", got[0])
	}
}

// 監査M5回帰: 上流が接続を切った場合(中途半端なchunkの後にEOF)、チャネルは閉じる前に
// Err≠nilを1つ流すこと(正常完了と区別して[DONE]を送らせる前提の契約)。
func TestOpenAIAdapter_ChatStream_UpstreamCut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"1\"}\n\n")
		w.(http.Flusher).Flush() // chunkを先にクライアントへ到達させる
		// [DONE]を送らずに接続を切断する(HijackerでRST代わり)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer srv.Close()

	a := NewOpenAI(srv.URL, "test-key")
	ch, err := a.ChatStream(context.Background(), &ChatRequest{
		Alias: "pi-fast", ResolvedModel: "gpt-4.1-mini",
		RawBody: []byte(`{"model":"pi-fast","stream":true}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	sawData, sawErr := false, error(nil)
	for ev := range ch {
		if ev.Err != nil {
			sawErr = ev.Err
			break
		}
		sawData = true
	}
	if !sawData {
		t.Fatal("切断前のchunkが1つも届いていない")
	}
	if sawErr == nil {
		t.Fatal("上流切断がエラーイベントとして報告されていない(監査M5回帰)")
	}
}

// 監査M5回帰: [DONE]を送らず正常EOFで終わった場合もエラーイベントが届くこと。
func TestOpenAIAdapter_ChatStream_EndsWithoutDone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"1\"}\n\n")
		// Writeを終える=正常EOFだが[DONE]なし
	}))
	defer srv.Close()

	a := NewOpenAI(srv.URL, "test-key")
	ch, err := a.ChatStream(context.Background(), &ChatRequest{
		Alias: "pi-fast", ResolvedModel: "gpt-4.1-mini",
		RawBody: []byte(`{"model":"pi-fast","stream":true}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	var lastErr error
	for ev := range ch {
		lastErr = ev.Err
	}
	if lastErr == nil {
		t.Fatal("[DONE]なしの終端がエラーとして報告されていない(監査M5回帰)")
	}
	if !strings.Contains(lastErr.Error(), "[DONE]") {
		t.Fatalf("エラー文言が実態と合わない: %v", lastErr)
	}
}

// 正常([DONE]あり)のときエラーイベントを出さないことの担保。
func TestOpenAIAdapter_ChatStream_DoneProducesNoError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"1\"}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	a := NewOpenAI(srv.URL, "test-key")
	ch, err := a.ChatStream(context.Background(), &ChatRequest{
		Alias: "pi-fast", ResolvedModel: "gpt-4.1-mini",
		RawBody: []byte(`{"model":"pi-fast","stream":true}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	for ev := range ch {
		if ev.Err != nil {
			t.Fatalf("normal [DONE] completion reported an error: %v", ev.Err)
		}
	}
}

// 監査L4回帰: 上限を超える非stream応答はエラーになる(切り詰めて200を返さない)。
func TestOpenAIAdapter_Chat_TooLargeReportsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// maxUpstreamBody(32MiB)+1バイトを書く
		buf := make([]byte, maxUpstreamBody+1)
		for i := range buf {
			buf[i] = 'x'
		}
		_, _ = w.Write(buf)
	}))
	defer srv.Close()

	a := NewOpenAI(srv.URL, "k")
	_, err := a.Chat(context.Background(), &ChatRequest{
		Alias: "pi-fast", ResolvedModel: "m", RawBody: []byte(`{}`),
	})
	if err == nil {
		t.Fatal("上限超応答がエラーになっていない(監査L4回帰)")
	}
	if !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("上限超のエラーでない: %v", err)
	}
}
