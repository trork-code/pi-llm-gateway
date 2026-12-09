package wizard

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trork-code/pi-llm-gateway/internal/config"
	"github.com/trork-code/pi-llm-gateway/internal/ops"
	"github.com/trork-code/pi-llm-gateway/internal/secrets"
	"github.com/trork-code/pi-llm-gateway/internal/setup"
)

// TestMain はユニットテスト全体で上流カタログ取得をスタブに差し替える
// (wizardの対話系テストが実ネットワークに触れないようにする。ListUpstreamModels
// 自体の疎通テストは catalog_live タグ付きで別途手動実行)。
func TestMain(m *testing.M) {
	prev := listUpstreamImpl
	listUpstreamImpl = func(baseURL, apiKey string, timeout time.Duration) ([]UpstreamModel, error) {
		slog.Debug("catalog fetch stubbed in tests", "baseURL", baseURL)
		return nil, errCatalogUnavailable
	}
	code := m.Run()
	listUpstreamImpl = prev
	os.Exit(code)
}

// errCatalogUnavailable はTestMainスタブが返すフォールバック引き金のエラー。
var errCatalogUnavailable = errors.New("catalog unavailable (stub)")

func TestResolveAPIKeySource(t *testing.T) {
	if k, err := ResolveAPIKeySource("plain-key", nil); err != nil || k != "plain-key" {
		t.Fatalf("plain: %v %v", k, err)
	}
	t.Setenv("WIZ_TEST_KEY", "from-env")
	if k, err := ResolveAPIKeySource("env:WIZ_TEST_KEY", nil); err != nil || k != "from-env" {
		t.Fatalf("env: %v %v", k, err)
	}
	if _, err := ResolveAPIKeySource("env:WIZ_TEST_MISSING", nil); err == nil {
		t.Fatal("未設定envはエラーになるべき")
	}
	f := filepath.Join(t.TempDir(), "k.txt")
	os.WriteFile(f, []byte(" from-file \n"), 0o600)
	if k, err := ResolveAPIKeySource("file:"+f, nil); err != nil || k != "from-file" {
		t.Fatalf("file: %v %v", k, err)
	}
	if k, err := ResolveAPIKeySource("-", strings.NewReader("  from-stdin \n\n")); err != nil || k != "from-stdin" {
		t.Fatalf("stdin: %v %v", k, err)
	}
	if _, err := ResolveAPIKeySource("", nil); err == nil {
		t.Fatal("空はエラー")
	}
}

func TestGenerateGatewayKey(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 5; i++ {
		k, err := GenerateGatewayKey()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(k, "gk-") || len(k) != 3+32 {
			t.Fatalf("形式不正: %q", k)
		}
		if seen[k] {
			t.Fatalf("重複生成: %q", k)
		}
		seen[k] = true
	}
}

func TestCatalog(t *testing.T) {
	ids := EnabledIDs()
	if len(ids) != 5 {
		t.Fatalf("選択可能providerは5つ: %v", ids)
	}
	for _, id := range ids {
		p, ok := Look(id)
		if !ok || p.BaseURL == "" || p.EnvVar == "" || p.Suggest == "" || p.CW == 0 {
			t.Fatalf("カタログ不完全: %s -> %+v", id, p)
		}
	}
	if a, ok := Look("anthropic"); ok && !a.Disabled {
		t.Fatal("anthropicは未実装のためDisabledであるべき")
	}
	p, found := DetectEnv(func(name string) string {
		if name == "GROQ_API_KEY" {
			return "x"
		}
		return ""
	})
	if !found || p.ID != "groq" {
		t.Fatalf("env検知失敗: %v %v", found, p)
	}
}

// runSetupOnce は非対話initを1回実行し、pi models.json をテスト場所へ向ける。
func runSetupOnce(t *testing.T, dir, alias string) *Summary {
	t.Helper()
	t.Setenv("GATEWAY_PI_MODELS", filepath.Join(dir, "pi", "agent", "models.json"))
	sum, err := RunSetup(Options{
		RuntimeDir: dir,
		Provider:   "ollamacloud",
		APIKeySpec: "env:WIZ_FLOW_KEY",
		Model:      "gpt-oss:120b",
		Alias:      alias,
		Pi:         true,
		Startup:    "manual",
		Port:       "18099",
		Yes:        true,
		Quiet:      true, // 上流検証(実ネットワーク)はテスト対象外
		Stdin:      strings.NewReader(""),
	}, io.Discard)
	if err != nil {
		t.Fatalf("RunSetup失敗: %v", err)
	}
	t.Cleanup(func() { os.Unsetenv("GATEWAY_PI_MODELS") })
	return sum
}

func TestRunSetup_FullFlow(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WIZ_FLOW_KEY", "test-provider-key-123")
	sum := runSetupOnce(t, dir, "pi-e2e")

	// runtime dir の構成物
	paths := setup.Layout(dir)
	for _, p := range []string{paths.SetupJSON, paths.Config, paths.Identity, paths.Secrets, paths.Launcher, paths.Bin} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("生成物が無い: %s (%v)", p, err)
		}
	}
	// identity は owner-only(WindowsのPerm()は常に0666表示のためunixのみ検査)
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(paths.Identity); err == nil {
			if st.Mode().Perm()&0o077 != 0 {
				t.Fatalf("identity の権限が緩い: %v", st.Mode())
			}
		}
	}
	// config は config.Load で検証可能(起動可能形)
	cfg, err := config.Load(paths.Config)
	if err != nil {
		t.Fatalf("生成configが不正: %v", err)
	}
	if cfg.DefaultModel != "pi-e2e" {
		t.Fatalf("default_model不正: %s", cfg.DefaultModel)
	}
	if _, ok := cfg.Resolve("pi-e2e"); !ok {
		t.Fatal("エイリアスが無い")
	}

	// secrets は identity で復号でき、鍵が入っている
	idData, _ := os.ReadFile(paths.Identity)
	sec, err := secrets.Load(secrets.LoadOptions{EncryptedPath: paths.Secrets,
		Identity: strings.NewReader(strings.TrimSpace(string(idData)))})
	if err != nil {
		t.Fatal(err)
	}
	if keys := sec.AllGatewayKeys(); len(keys) != 1 || !strings.HasPrefix(keys[0], "gk-") {
		t.Fatalf("gatewayキー不正: %v", keys)
	}
	if sec.APIKeys["ollamacloud"] != "test-provider-key-123" {
		t.Fatalf("providerキー不正: %v", sec.APIKeys)
	}
	if !strings.HasPrefix(sum.GatewayKeyFP, "gk-") {
		t.Fatalf("サマリのFP不正: %q", sum.GatewayKeyFP)
	}

	// pi models.json: gatewayのみ書かれている
	piPath := os.Getenv("GATEWAY_PI_MODELS")
	data, _ := os.ReadFile(piPath)
	var top map[string]any
	json.Unmarshal(data, &top)
	prov := top["providers"].(map[string]any)
	gw, ok := prov["gateway"].(map[string]any)
	if !ok {
		t.Fatalf("gatewayブロックが無い: %s", data)
	}
	if gw["apiKey"].(string) != sec.AllGatewayKeys()[0] {
		t.Fatalf("models.jsonのキーがsecretsと不一致: %v vs %v", gw["apiKey"], sec.AllGatewayKeys()[0])
	}
	if gw["baseUrl"] != "http://127.0.0.1:18099/v1" {
		t.Fatalf("baseUrl不正: %v", gw["baseUrl"])
	}
	if gw["api"] != "openai-completions" {
		t.Fatalf("api不正: %v", gw["api"])
	}
	// setup.json にキー値が載っていない
	stData, _ := os.ReadFile(paths.SetupJSON)
	if strings.Contains(string(stData), "test-provider-key-123") || strings.Contains(string(stData), "gk-") {
		t.Fatalf("setup.jsonに秘匿値が混入: %s", stData)
	}
	// ランチャに identity 値を書かない(file modeでidentityパス参照のみ)
	launcher, _ := os.ReadFile(paths.Launcher)
	if strings.Contains(string(launcher), "test-provider-key-123") ||
		strings.Contains(string(launcher), sec.AllGatewayKeys()[0]) {
		t.Fatal("ランチャに実キーが書かれた")
	}
}

func TestRunSetup_RerunPreservesGatewayKey(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WIZ_FLOW_KEY", "test-provider-key-123")
	runSetupOnce(t, dir, "pi-e2e")
	piPath := os.Getenv("GATEWAY_PI_MODELS")

	keyOf := func() string {
		data, _ := os.ReadFile(piPath)
		var top map[string]any
		json.Unmarshal(data, &top)
		gw := top["providers"].(map[string]any)["gateway"].(map[string]any)
		return gw["apiKey"].(string)
	}
	before := keyOf()
	// 同じ内容で2回目: キーは流用され、ブロックが重複しない
	runSetupOnce(t, dir, "pi-e2e")
	if got := keyOf(); got != before {
		t.Fatalf("gatewayキーが流用されなかった: %s != %s", got, before)
	}
	data, _ := os.ReadFile(piPath)
	if strings.Count(string(data), `"apiKey"`) != 1 {
		t.Fatalf("gatewayブロックが重複: %s", data)
	}
	// 別エイリアス追加(メニュー相当)後に3回目 → models.json に反映
	paths := setup.Layout(dir)
	secData, _ := os.ReadFile(paths.Config)
	if err := ops.UpsertAlias(paths.Config, ops.AliasSpec{Alias: "pi-second",
		Provider: "ollamacloud", Model: "m2"}); err != nil {
		t.Fatal(err)
	}
	_ = secData
	runSetupOnce(t, dir, "pi-e2e")
	data, _ = os.ReadFile(piPath)
	// pi id=実モデル名(新規約): models.jsonのidはエントリのmodelフィールド
	if !strings.Contains(string(data), "m2") ||
		!strings.Contains(string(data), "gpt-oss:120b") {
		t.Fatalf("models.jsonに新aliasが反映されていない: %s", data)
	}
	if keyOf() != before {
		t.Fatal("キーが変更された")
	}
	// backupが作られている(2回目以降)
	baks, _ := filepath.Glob(piPath + ".bak-*")
	if len(baks) == 0 {
		t.Fatal("2回目以降の実行でバックアップが作られるべき")
	}
}

func TestRunSetup_ResidentKeepsStartup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WIZ_FLOW_KEY", "k")
	out := &strings.Builder{}
	sum, err := RunSetup(Options{RuntimeDir: dir, Provider: "ollamacloud",
		APIKeySpec: "env:WIZ_FLOW_KEY", Startup: "resident", Port: "18099",
		Yes: true, Stdin: strings.NewReader("")}, out)
	if err != nil {
		t.Fatal(err)
	}
	// バッチ3: residentはsetup.jsonにそのまま焼く(serveがドーマントで起動、OS登録は対話AutoInstallのみ実行)
	if sum.Startup != "resident" {
		t.Fatalf("residentはmanualへダウングレードしない(バッチ3): %q", sum.Startup)
	}
	if !strings.Contains(out.String(), "autostart install") {
		t.Fatalf("非対話時のautostart install案内が無い: %s", out)
	}
	paths := setup.Layout(dir)
	st, err := setup.LoadState(paths)
	if err != nil || st == nil {
		t.Fatal(err)
	}
	if st.Startup != "resident" {
		t.Fatalf("setup.jsonのstartup: %q", st.Startup)
	}
}

func TestRunSetup_Errors(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WIZ_FLOW_KEY", "k")
	t.Setenv("GATEWAY_PI_MODELS", filepath.Join(dir, "pi", "agent", "models.json"))
	if _, err := RunSetup(Options{Provider: "anthropic", APIKeySpec: "env:WIZ_FLOW_KEY",
		Yes: true, Stdin: strings.NewReader("")}, io.Discard); err == nil {
		t.Fatal("anthropic(未実装)は拒否されるべき")
	}
	if _, err := RunSetup(Options{Provider: "ollamacloud", APIKeySpec: "env:WIZ_NOPE",
		Yes: true, Stdin: strings.NewReader("")}, io.Discard); err == nil {
		t.Fatal("未設定envはエラーになるべき")
	}
	if _, err := RunSetup(Options{Provider: "ollamacloud", APIKeySpec: "env:WIZ_FLOW_KEY",
		Alias: "bad alias!", Yes: true, Stdin: strings.NewReader("")}, io.Discard); err == nil {
		t.Fatal("不正aliasは拒否されるべき")
	}
	if _, err := RunSetup(Options{Provider: "ollamacloud", Yes: true,
		Stdin: strings.NewReader("")}, io.Discard); err == nil {
		t.Fatal("api-key未指定はエラーになるべき")
	}
	// openai は正当(providerとして有効)。runtime必須(実環境へ触れない)
	if _, err := RunSetup(Options{RuntimeDir: dir, Provider: "openai", Model: "gpt-4.1-mini",
		APIKeySpec: "env:WIZ_FLOW_KEY", Yes: true, Quiet: true,
		Stdin: strings.NewReader("")}, io.Discard); err != nil {
		t.Fatalf("openaiは有効であるべき: %v", err)
	}
}

// TestRunSetup_SkipModel は --skip-model: キー/identity/config(空models)/ランチャ/setup.json
// を生成し、models にはエントリを書かない。既存環境の models は壊さない。
func TestRunSetup_SkipModel(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WIZ_FLOW_KEY", "k")
	t.Setenv("GATEWAY_PI_MODELS", filepath.Join(dir, "pi", "agent", "models.json"))
	out := &strings.Builder{}
	sum, err := RunSetup(Options{RuntimeDir: dir, Provider: "ollamacloud",
		APIKeySpec: "env:WIZ_FLOW_KEY", SkipModel: true, Startup: "manual",
		Port: "18099", Yes: true, Quiet: true, Stdin: strings.NewReader("")}, out)
	if err != nil {
		t.Fatalf("RunSetup(skip): %v", err)
	}
	if sum.Model != "" || sum.Alias != "" {
		t.Fatalf("skip時のサマリはmodel/alias空: %+v", sum)
	}
	paths := setup.Layout(dir)
	// 生成物は揃う(通常initと同等)
	for _, p := range []string{paths.SetupJSON, paths.Config, paths.Identity, paths.Secrets, paths.Launcher, paths.Bin} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("生成物が無い: %s (%v)", p, err)
		}
	}
	// config: models は空・provider は登録される
	cfgPath := paths.Config
	data, _ := os.ReadFile(cfgPath)
	if strings.Contains(string(data), "gpt-oss") {
		t.Fatalf("skipでもmodelsにモデルが書かれた: %s", data)
	}
	if !strings.Contains(string(data), "ollamacloud") {
		t.Fatalf("provider登録が無い: %s", data)
	}
	// secrets: providerキー+gatewayキーが入って復号できる
	idData, _ := os.ReadFile(paths.Identity)
	sec, err := secrets.Load(secrets.LoadOptions{EncryptedPath: paths.Secrets,
		Identity: strings.NewReader(strings.TrimSpace(string(idData)))})
	if err != nil {
		t.Fatal(err)
	}
	if sec.APIKeys["ollamacloud"] != "k" {
		t.Fatalf("providerキー不正: %v", sec.APIKeys)
	}
	if keys := sec.AllGatewayKeys(); len(keys) != 1 || !strings.HasPrefix(keys[0], "gk-") {
		t.Fatalf("gatewayキー不正: %v", keys)
	}
	if !strings.HasPrefix(sum.GatewayKeyFP, "gk-") {
		t.Fatalf("gatewayKeyFP不正: %q", sum.GatewayKeyFP)
	}
	// setup.json: default_model は空のまま
	st, err := setup.LoadState(paths)
	if err != nil || st == nil {
		t.Fatal(err)
	}
	if st.DefaultModel != "" {
		t.Fatalf("skip時にdefault_modelが設定された: %q", st.DefaultModel)
	}
	if len(st.Aliases) != 0 {
		t.Fatalf("skip時にaliasesが設定された: %v", st.Aliases)
	}

	// 後から通常initでモデルを追加すると、gatewayキーとproviderキーは保全される
	sum2, err := RunSetup(Options{RuntimeDir: dir, Provider: "ollamacloud",
		APIKeySpec: "env:WIZ_FLOW_KEY", Model: "gpt-oss:120b", Pi: false,
		Startup: "manual", Port: "18099", Yes: true, Quiet: true,
		Stdin: strings.NewReader("")}, io.Discard)
	if err != nil {
		t.Fatalf("後からのモデル追加が失敗: %v", err)
	}
	if sum2.Model != "gpt-oss:120b" {
		t.Fatalf("モデルが登録されていない: %+v", sum2)
	}
	sec2, err := secrets.Load(secrets.LoadOptions{EncryptedPath: paths.Secrets,
		Identity: strings.NewReader(strings.TrimSpace(string(idData)))})
	if err != nil {
		t.Fatal(err)
	}
	if keys1, keys2 := sec.AllGatewayKeys(), sec2.AllGatewayKeys(); len(keys2) != 1 || keys1[0] != keys2[0] {
		t.Fatalf("gatewayキーが流用されていない: %v -> %v", keys1, keys2)
	}
}

// TestRunInteractive_SkipModel はモデル設問を空Enterした場合、pi登録質問を飛ばして
// ウィザードが完走すること(サマリのmodelが空・pi models.json を書かない)。
func TestRunInteractive_SkipModel(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WIZ_FLOW_KEY", "k")
	piPath := filepath.Join(dir, "pi", "agent", "models.json")
	t.Setenv("GATEWAY_PI_MODELS", piPath)
	// 最初の質問「Start setup now?」→ y
	// [1/5] provider: 1(ollamacloud)
	// [2/5] API key: env:WIZ_FLOW_KEY
	// [3/5] model: skip(明示トークン)
	// [5/5] startup: 2(manual)
	// 最後の「Start the gateway now?」には答えずEOF(startGatewayNow はcmd層の担当でここでは呼ばれない)
	in := "y\n1\nenv:WIZ_FLOW_KEY\nskip\n2\n"
	out := &strings.Builder{}
	sum, _, err := RunInteractive(Options{RuntimeDir: dir, Yes: false,
		Port: "18099", Stdin: strings.NewReader(in)}, strings.NewReader(in+"\n"), out)
	if err != nil {
		t.Fatalf("RunInteractive(skip): %v\n出力:\n%s", err, out)
	}
	if out.String() == "" || !strings.Contains(out.String(), "[3/5]") {
		t.Fatalf("ウィザード設問が出ていない:\n%s", out)
	}
	if piReg := strings.Count(out.String(), "Register the `gateway` provider"); piReg != 0 {
		t.Fatalf("skip時はpi登録質問を出さない:\n%s", out)
	}
	if sum.Model != "" {
		t.Fatalf("skip時のサマリmodel: %+v", sum)
	}
	if data, err := os.ReadFile(piPath); err == nil && strings.Contains(string(data), "gateway") {
		t.Fatalf("skip時にpi models.jsonが書かれた: %s", data)
	}
}

// stubCatalog は askModelCatalog の上流一覧取得をテスト用に差し替える。
// 呼び出されたことを記録する(フォールバック検証用)。
type stubCatalog struct {
	calls int64
	items []UpstreamModel
	err   error
}

var catalogStub atomic.Pointer[stubCatalog]

func installCatalogStub(t *testing.T, items []UpstreamModel, err error) *stubCatalog {
	t.Helper()
	s := &stubCatalog{items: items, err: err}
	catalogStub.Store(s)
	prev := listUpstreamImpl
	listUpstreamImpl = func(baseURL, apiKey string, timeout time.Duration) ([]UpstreamModel, error) {
		s.calls++
		return s.items, s.err
	}
	t.Cleanup(func() {
		listUpstreamImpl = prev
		catalogStub.Store(nil)
	})
	return s
}

// --- askModelCatalog(上流カタログ選択) --------------------------------------

func catalogProv() Provider {
	p, _ := Look("ollamacloud")
	return p
}

// 番号選択: 一覧が提示され、番号で選べる。skipトークンも有効。
func TestAskModelCatalog_PickByNumber(t *testing.T) {
	_ = installCatalogStub(t, []UpstreamModel{
		{ID: "gpt-oss:120b", Created: 99},
		{ID: "minimax-m3.1-flash", Created: 120, Popular: true},
		{ID: "glm-5.3:cloud", Created: 50},
	}, nil)
	prov := catalogProv()
	in := bufio.NewReader(strings.NewReader("2\n"))
	out := &strings.Builder{}
	model, ok := askModelCatalog(in, out, prov, "k")
	if !ok {
		t.Fatalf("選択が失敗: %s", out.String())
	}
	if model != "minimax-m3.1-flash" {
		t.Fatalf("selected = %q, want minimax-m3.1-flash\n出力:\n%s", model, out.String())
	}
	if !strings.Contains(out.String(), "[popular]") {
		t.Errorf("popular タグ表示が無い:\n%s", out.String())
	}
}

// 手入力: 候補に無いモデル名を直接入れるとそのまま採用される。
func TestAskModelCatalog_ManualEntry(t *testing.T) {
	_ = installCatalogStub(t, []UpstreamModel{{ID: "gpt-oss:120b"}}, nil)
	prov := catalogProv()
	in := bufio.NewReader(strings.NewReader("my-fine-tune:7b\n"))
	out := &strings.Builder{}
	model, ok := askModelCatalog(in, out, prov, "k")
	if !ok || model != "my-fine-tune:7b" {
		t.Fatalf("model = %q, ok = %v (出力: %s)", model, ok, out.String())
	}
}

// skipトークン: 空文字列を返す(ウィザード側で SkipModel に変換)。
func TestAskModelCatalog_SkipToken(t *testing.T) {
	_ = installCatalogStub(t, []UpstreamModel{{ID: "gpt-oss:120b"}}, nil)
	prov := catalogProv()
	in := bufio.NewReader(strings.NewReader("SKIP\n"))
	out := &strings.Builder{}
	model, ok := askModelCatalog(in, out, prov, "k")
	if !ok || model != "" {
		t.Fatalf("model = %q, ok = %v", model, ok)
	}
}

// 空Enter → 既定(Suggest)。
func TestAskModelCatalog_EmptyEnterTakesSuggest(t *testing.T) {
	_ = installCatalogStub(t, []UpstreamModel{{ID: "gpt-oss:120b"}}, nil)
	prov := catalogProv() // Suggest = gpt-oss:120b
	in := bufio.NewReader(strings.NewReader("\n"))
	out := &strings.Builder{}
	model, ok := askModelCatalog(in, out, prov, "k")
	if !ok || model != prov.Suggest {
		t.Fatalf("model = %q (want %q), ok = %v", model, prov.Suggest, ok)
	}
}

// f(無料のみ): pricing解釈済みの [free] だけを再表示し、そこから番号選択できる。
func TestAskModelCatalog_FreeFilter(t *testing.T) {
	_ = installCatalogStub(t, []UpstreamModel{
		{ID: "paid/model-1", Created: 30},
		{ID: "vendor/model-name:free", Free: true, Created: 20},
		{ID: "vendor/another:free", Free: true, Created: 10},
	}, nil)
	prov, _ := Look("openrouter")
	in := bufio.NewReader(strings.NewReader("f\n2\n"))
	out := &strings.Builder{}
	model, ok := askModelCatalog(in, out, prov, "k")
	if !ok {
		t.Fatalf("選択失敗:\n%s", out.String())
	}
	if model != "vendor/another:free" {
		t.Fatalf("model = %q, want 2番目のfree\n出力:\n%s", model, out.String())
	}
}

// p(popularのみ): Popular のだけ再表示(Suggestの自動追加は行われないproviderで検証)。
func TestAskModelCatalog_PopularFilter(t *testing.T) {
	_ = installCatalogStub(t, []UpstreamModel{
		{ID: "a/popular-1", Popular: true},
		{ID: "b/normal", Created: 5},
		{ID: "c/popular-2", Popular: true},
	}, nil)
	prov := Provider{ID: "test", Title: "Test", BaseURL: "http://127.0.0.1:1/v1", Suggest: "a/popular-1"}
	in := bufio.NewReader(strings.NewReader("p\n2\n"))
	out := &strings.Builder{}
	model, ok := askModelCatalog(in, out, prov, "k")
	if !ok {
		t.Fatalf("選択失敗:\n%s", out.String())
	}
	if model != "c/popular-2" {
		t.Fatalf("model = %q (出力:\n%s)", model, out.String())
	}
}

// s(検索): 部分一致で絞ってから番号選択。
func TestAskModelCatalog_Search(t *testing.T) {
	_ = installCatalogStub(t, []UpstreamModel{
		{ID: "llama-3.3-70b"},
		{ID: "gpt-oss:120b"},
		{ID: "llama-3.1-8b"},
	}, nil)
	prov := catalogProv()
	in := bufio.NewReader(strings.NewReader("s\nllama\n2\n"))
	out := &strings.Builder{}
	model, ok := askModelCatalog(in, out, prov, "k")
	if !ok {
		t.Fatalf("選択失敗:\n%s", out.String())
	}
	if model != "llama-3.1-8b" {
		t.Fatalf("model = %q (want llama-3.1-8b)\n出力:\n%s", model, out.String())
	}
}

// 一覧取得失敗(ネット不通等)→ askModel が手入力へフォールバック(TestMainのスタブが使える)。
func TestAskModel_FallsBackToManualOnFailure(t *testing.T) {
	prov := catalogProv()
	in := bufio.NewReader(strings.NewReader("gpt-oss:120b\n"))
	out := &strings.Builder{}
	model, ok := askModel(in, out, prov, "k")
	if !ok || model != "gpt-oss:120b" {
		t.Fatalf("フォールバック後のmodel = %q, ok = %v", model, ok)
	}
	if !strings.Contains(out.String(), "upstream catalog unavailable") {
		t.Fatalf("フォールバックの案内が無い:\n%s", out.String())
	}
	// skipトークンはフォールバック経路でも動く(AskModelPlain)
	in = bufio.NewReader(strings.NewReader("skip\n"))
	out = &strings.Builder{}
	model, ok = askModel(in, out, prov, "")
	if !ok || model != "" {
		t.Fatalf("skip = %q, ok = %v", model, ok)
	}
}
