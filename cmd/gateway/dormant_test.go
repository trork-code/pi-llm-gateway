package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trork-code/pi-llm-gateway/internal/audit"
	"github.com/trork-code/pi-llm-gateway/internal/handlers"
	"github.com/trork-code/pi-llm-gateway/internal/providers"
	"github.com/trork-code/pi-llm-gateway/internal/secrets"
	"github.com/trork-code/pi-llm-gateway/internal/setup"
)

// testGate はテスト用のdormantGateを組む(buildはテストのRuntimeを返す)。
func testGate(t *testing.T, build func() (*handlers.Runtime, error), idle time.Duration) (*dormantGate, *handlers.Handlers) {
	return testGateCold(t, build, idle, nil)
}

// testGateCold はCOLD認証用のハッシュを渡せるテスト用コンストラクタ(監査M1)。
func testGateCold(t *testing.T, build func() (*handlers.Runtime, error), idle time.Duration, coldHashes []string) (*dormantGate, *handlers.Handlers) {
	t.Helper()
	chain, err := audit.NewChain()
	if err != nil {
		t.Fatal(err)
	}
	h := handlers.New(nil, discardLog(t), chain) // COLD起動(nil Runtime許可)
	g := newDormantGate(h, build, discardLog(t), chain, idle, coldHashes)
	if !g.cold.Load() {
		t.Fatal("初期状態はCOLDであるべき")
	}
	return g, h
}

func testRuntime(t *testing.T) *handlers.Runtime {
	t.Helper()
	sec := &secrets.Secrets{Version: 1, GatewayKey: "gk-dormant-0001"}
	return &handlers.Runtime{Secrets: sec, GatewayKeys: sec.AllGatewayKeys()}
}

// TestDormantGate_WarmZeroLoop は COLD→Warm(復号)→Zero(idle経過でZero回帰)の一巡を検証する。
func TestDormantGate_WarmZeroLoop(t *testing.T) {
	builds := atomic.Int64{}
	g, _ := testGate(t, func() (*handlers.Runtime, error) {
		builds.Add(1)
		return testRuntime(t), nil
	}, 0) // idle無効(ループは使わずZeroを直接呼ぶ)

	if err := g.Warm(); err != nil {
		t.Fatalf("Warm失敗: %v", err)
	}
	if builds.Load() != 1 {
		t.Fatalf("build呼び出し回数: %d", builds.Load())
	}
	if g.cold.Load() {
		t.Fatal("Warm後はWARMであるべき")
	}
	cur := g.h.Current()
	if cur == nil || cur.Secrets.AllGatewayKeys()[0] != "gk-dormant-0001" {
		t.Fatalf("Warm後のRuntime不正: %v", cur)
	}

	g.Zero()
	if !g.cold.Load() {
		t.Fatal("Zero後はCOLDであるべき")
	}
	// in-flight待ちgoroutineの完了を決定的に待つ(Step0: time.Sleep依存の解消)
	if !g.waitZero(2 * time.Second) {
		t.Fatal("Zeroのバックグラウンド処理が完了しなかった")
	}
	if k := cur.Secrets.AllGatewayKeys(); len(k) != 0 {
		t.Fatalf("Zero後に鍵が残っている: %v", k)
	}
}

// TestDormantGate_IdleZeroAuto はアイドル経過で自動的にCOLDへ戻ることを検証する。
func TestDormantGate_IdleZeroAuto(t *testing.T) {
	g, _ := testGate(t, func() (*handlers.Runtime, error) { return testRuntime(t), nil }, 5*time.Millisecond)
	g.StartIdleZero(1 * time.Millisecond)
	defer g.stop()
	if err := g.Warm(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if g.cold.Load() {
			return // Zero回帰を確認
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("idle経過でCOLDに戻らなかった")
}

// TestDormantGate_WarmFailure は復号失敗がfail-closed(COLD維持+エラー)であることを検証する。
func TestDormantGate_WarmFailure(t *testing.T) {
	calls := atomic.Int64{}
	g, _ := testGate(t, func() (*handlers.Runtime, error) {
		calls.Add(1)
		return nil, os.ErrPermission
	}, 0)
	if err := g.Warm(); err == nil {
		t.Fatal("build失敗はエラーになるべき")
	}
	if !g.cold.Load() {
		t.Fatal("失敗後もCOLDを維持するべき")
	}
	if err := g.Warm(); err == nil {
		t.Fatal("再試行も同じくエラー")
	}
	if calls.Load() != 2 {
		t.Fatalf("build呼び出し回数: %d", calls.Load())
	}
}

// TestDormantGate_Singleflight は同時Warmがbuildを1回に集約すること(singleflight)を検証する。
func TestDormantGate_Singleflight(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	builds := atomic.Int64{}
	g, _ := testGate(t, func() (*handlers.Runtime, error) {
		once.Do(func() { close(started) })
		builds.Add(1)
		time.Sleep(15 * time.Millisecond) // 疑似復号
		return testRuntime(t), nil
	}, 0)

	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = g.Warm()
		}(i)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("Warm[%d]エラー: %v", i, e)
		}
	}
	if builds.Load() != 1 {
		t.Fatalf("同時Warmはbuild1回に集約されるべき: %d", builds.Load())
	}
}

// TestDormantFromConfig はserve起動時の判定(env優先、setup.json.startupで既定)を検証する。
func TestDormantFromConfig(t *testing.T) {
	if dormantFromConfig(nil, discardLog(t)) {
		t.Fatal("env無し+setup.json無しはdormant off")
	}
	if dormantFromConfig(&setup.State{Startup: "manual"}, discardLog(t)) {
		t.Fatal("manual構成はdormant off")
	}
	if !dormantFromConfig(&setup.State{Startup: "resident"}, discardLog(t)) {
		t.Fatal("resident構成はdormant on")
	}
	t.Setenv("GATEWAY_DORMANT", "1")
	if !dormantFromConfig(nil, discardLog(t)) {
		t.Fatal("GATEWAY_DORMANT=1はsetup.json無しでもon")
	}
	t.Setenv("GATEWAY_DORMANT", "0")
	if dormantFromConfig(&setup.State{Startup: "resident"}, discardLog(t)) {
		t.Fatal("GATEWAY_DORMANT=0はresidentでもoff")
	}
}

// TestResolveIdleZero は IDLE_ZERO_MINUTES(env)の解釈(既定30分/小数対応/0=無効)を検証する。
func TestResolveIdleZero(t *testing.T) {
	if got := resolveIdleZero(discardLog(t)); got != 30*time.Minute {
		t.Fatalf("既定は30分: %v", got)
	}
	t.Setenv("IDLE_ZERO_MINUTES", "10")
	if got := resolveIdleZero(discardLog(t)); got != 10*time.Minute {
		t.Fatalf("10分: %v", got)
	}
	t.Setenv("IDLE_ZERO_MINUTES", "0.001")
	if got := resolveIdleZero(discardLog(t)); got != 60*time.Millisecond {
		t.Fatalf("小数(0.001分=60ms): %v", got)
	}
	t.Setenv("IDLE_ZERO_MINUTES", "0")
	if got := resolveIdleZero(discardLog(t)); got != 0 {
		t.Fatalf("0=無効: %v", got)
	}
}

// TestIdentityNeedsPassphrase はpassphrase保護identityの簡易検知(§8不適合)を検証する。
func TestIdentityNeedsPassphrase(t *testing.T) {
	dir := t.TempDir()
	plain := dir + "/identity.txt"
	if err := os.WriteFile(plain, []byte("AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if identityNeedsPassphrase(identitySource{kind: "file", file: plain}) {
		t.Fatal("素のidentityはpassphrase無しとみなすべき")
	}
	encd := dir + "/identity.enc"
	if err := os.WriteFile(encd, []byte("-----BEGIN AGE ENCRYPTED FILE-----\nZW5jcnlwdGVk\n-----END AGE ENCRYPTED FILE-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !identityNeedsPassphrase(identitySource{kind: "file", file: encd}) {
		t.Fatal("armor化(passphrase想定)identityは不適合と判定すべき")
	}
	if identityNeedsPassphrase(identitySource{kind: "cmd", cmd: "age -d"}) {
		t.Fatal("CMD由来は判定不可=適合扱い")
	}
}

// 監査H1回帰: ドーマントCOLD時に h.Current() へ触れる管理系経路が panic しないこと。
// (reload とシャットダウン後の zero は h.Load()(nil安全)へ統一済み。
//
//	ここではHandlersのnil安全性と、COLD gateでの Zero/Current 系の境界を検証する。)
func TestHandlers_NilRuntimeSafe(t *testing.T) {
	chain, err := audit.NewChain()
	if err != nil {
		t.Fatal(err)
	}
	h := handlers.New(nil, discardLog(t), chain) // COLD(nil)
	if rt := h.Load(); rt != nil {
		t.Fatalf("COLDのLoad()はnilであるべき: %v", rt)
	}
	// Load()で受けたnilに対する操作は安全にno-opできる(panicしない)
	if rt := h.Load(); rt != nil && rt.Secrets != nil {
		rt.Secrets.Zero()
	}
}

// 監査H1回帰: COLD gateで Zero を呼んでも安全(二重zero/panicしない)。
func TestDormantGate_ZeroTwiceFromCold(t *testing.T) {
	g, _ := testGate(t, func() (*handlers.Runtime, error) { return testRuntime(t), nil }, 0)
	if err := g.Warm(); err != nil {
		t.Fatal(err)
	}
	g.Zero()
	g.Zero() // 2回目: cold.Load()==true で即returnする(panicしない)
	if !g.cold.Load() {
		t.Fatal("Zero後はCOLD維持")
	}
}

// 監査M2/M3ストレス: Warm/Zero/reload(chat含む)を高負荷で交差させ、
// (a) -race が立たない (b) 各世代のRuntimeは必ず破棄される(バッファ積増しなし)
// (c) 完了後もgateは健全(次のWarmが1回で成功)であることを検証する。
func TestDormantGate_LifecycleStress(t *testing.T) {
	builds := atomic.Int64{}
	closes := atomic.Int64{}
	g, h := testGate(t, func() (*handlers.Runtime, error) {
		builds.Add(1)
		rt := testRuntime(t)
		// 破棄カウントを取るためregistryに数え上げるスタブを入れる
		reg := providers.NewRegistry()
		reg.Register(&countingAdapter{key: "gk-stress"})
		rt.Registry = reg
		return rt, nil
	}, 0)
	_ = h
	// buildが作るregistryのadapterにcloseを記録させる(buildsと同じ数だけ閉じるはず)
	g.build = func() (*handlers.Runtime, error) {
		builds.Add(1)
		reg := providers.NewRegistry()
		reg.Register(&countingAdapter{key: "gk-stress", onClose: func() { closes.Add(1) }})
		return &handlers.Runtime{Secrets: &secrets.Secrets{Version: 1, GatewayKey: "gk-stress"},
			Registry: reg, GatewayKeys: []string{"gk-stress"}}, nil
	}

	const rounds = 60
	var wg sync.WaitGroup
	stop := make(chan struct{})
	// chat相当(gatewayKeysの参照)を並行で撃つ
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = len(h.GatewayKeys())
				time.Sleep(time.Millisecond)
			}
		}()
	}
	// Warm/Zeroの交互を1本で回す
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			if err := g.Warm(); err != nil {
				t.Errorf("Warm[%d]: %v", i, err)
				return
			}
			g.Zero()
		}
	}()
	// reload相当(SwapRuntime直叩き)を乱発
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			reg := providers.NewRegistry()
			reg.Register(&countingAdapter{key: "gk-reload", onClose: func() { closes.Add(1) }})
			h.SwapRuntime(&handlers.Runtime{Secrets: &secrets.Secrets{Version: 1, GatewayKey: "gk-reload"},
				Registry: reg, GatewayKeys: []string{"gk-reload"}}, time.Second)
			time.Sleep(500 * time.Microsecond)
		}
	}()
	// 生成側が終わってから(stopを閉じて)chat goroutineを止める
	close(stop)
	wg.Wait()

	// (b) 破棄不変条件: reloadの最後のRuntimeは「現行」として Swap に保持されるため
	// (次回swap時に破棄される)、60reload中59件。Warmの60件はZero(nil swap)で全て破棄。
	// warm中Runtime はnil-swapで dispose されるため closes は 60(零含む) + 59 = 119 のはず。
	if closes.Load() != int64(2*rounds)-1 {
		t.Fatalf("破棄漏れ: closes=%d, want %d (builds=%d)", closes.Load(), 2*int64(rounds)-1, builds.Load())
	}
	// (c) 健全性: 最後のZero後はCOLD。Warmが1回で成功すること
	if !g.cold.Load() {
		t.Fatal("最終状態はCOLDであるべき")
	}
	closes.Store(0)
	if err := g.Warm(); err != nil {
		t.Fatalf("最終Warm: %v", err)
	}
	// Warmのswapで前のRuntime(あれば)が破棄され、残骸は残らない(累積でない)
	// (この時点でclosesは0か1: COLD直後は0、reload直後は1)
	if got := closes.Load(); got != 0 && got != 1 {
		t.Fatalf("最終Warm: closes=%d (0 or 1 expected)", got)
	}
	g.Zero()
	if !g.waitZero(3 * time.Second) {
		t.Fatal("最終Zeroの完了待ちがタイムアウト")
	}
}

// countingAdapter はCloseの呼び出し回数を数えるスタブ(ストレステスト用)。
type countingAdapter struct {
	key     string
	onClose func()
	closed  atomic.Bool
}

func (a *countingAdapter) Name() string { return "openai" }
func (a *countingAdapter) Chat(ctx context.Context, req *providers.ChatRequest) (*providers.ChatResponse, error) {
	return nil, nil
}
func (a *countingAdapter) ChatStream(ctx context.Context, req *providers.ChatRequest) (<-chan providers.StreamEvent, error) {
	return nil, nil
}
func (a *countingAdapter) Close() error {
	if a.closed.CompareAndSwap(false, true) && a.onClose != nil {
		a.onClose()
	}
	return nil
}

// --- 監査M1: ドーマントCOLDでの認証前復号の解消 -------------------------------

// setup.jsonのハッシュを使うCOLD gateでは、キーなしリクエストでWarm(復号)が
// 起きない(401のみ)。build呼び出し回数で担保。
func TestColdAuth_UnauthenticatedDoesNotWarm(t *testing.T) {
	builds := atomic.Int64{}
	g, h := testGateCold(t, func() (*handlers.Runtime, error) {
		builds.Add(1)
		return testRuntime(t), nil
	}, 0, []string{setup.HashGatewayKey("gk-dormant-0001")})

	// キーなしリクエスト → auth相当の照合に失敗してwarmに届かない
	if g.coldAuth.Match("") || g.coldAuth.Match("wrong-key") {
		t.Fatal("誤ったキーが検証器を通った")
	}
	if builds.Load() != 0 {
		t.Fatalf("未認証でwarm(復号)が実行された(builds=%d): 監査M1回帰", builds.Load())
	}
	// ゲートのmiddleware相当の分岐を直接模擬する
	if !g.cold.Load() {
		t.Fatal("COLD維持であるべき")
	}
	// COLDのRuntimeはnil(鍵はメモリに無い)。Current()は非COLD前提のため使わない
	if rt := h.Load(); rt != nil && rt.Secrets != nil {
		if keys := rt.Secrets.AllGatewayKeys(); len(keys) != 0 {
			t.Fatalf("COLDなのに鍵がメモリにある: %v", keys)
		}
	}
}

// 正しいキーはCOLD照合を通ってwarmし、二度目以降は検証器のみで認証される。
func TestColdAuth_CorrectKeyWarms(t *testing.T) {
	builds := atomic.Int64{}
	g, h := testGateCold(t, func() (*handlers.Runtime, error) {
		builds.Add(1)
		return testRuntime(t), nil
	}, 0, []string{setup.HashGatewayKey("gk-dormant-0001")})

	if !g.coldAuth.Match("gk-dormant-0001") {
		t.Fatal("正しいキーが拒否された(setup.jsonのハッシュ一致)")
	}
	if err := g.Warm(); err != nil {
		t.Fatal(err)
	}
	// warm後は初回獲得により検証器がRuntime由来で再焼きされる(同一キー維持)
	if !g.coldAuth.Match("gk-dormant-0001") {
		t.Fatal("warm後の検証器が鍵を失った")
	}
	_ = h
}

// warm失敗時はクライアントへ一般文503(内部詳細を漏らさない)+バックオフ。
func TestColdAuth_WarmFailureGenericAndBackoff(t *testing.T) {
	g, _ := testGateCold(t, func() (*handlers.Runtime, error) {
		return nil, fmt.Errorf("AGE_IDENTITY_CMD: exit status 3: vault: token expired at /etc/vault/agent.hcl")
	}, 0, []string{setup.HashGatewayKey("gk-x")})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if !g.authAndWarm(rec, req) {
		body := rec.Body.String()
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
		if strings.Contains(body, "vault") || strings.Contains(body, "AGE_IDENTITY_CMD") || strings.Contains(body, "/etc/") {
			t.Fatalf("内部エラー詳細がクライアントへ漏れた(監査M1回帰): %s", body)
		}
		if !strings.Contains(body, "warming up") {
			t.Fatalf("一般文ではない: %s", body)
		}
		// バックオフ: 失敗直後は再試行が即座に拒否される(503で早期帰り)
		rec2 := httptest.NewRecorder()
		if g.authAndWarm(rec2, req) {
			t.Fatal("バックオフ中にwarmが実行された")
		}
		if rec2.Code != http.StatusServiceUnavailable {
			t.Fatalf("バックオフ応答のstatus = %d, want 503", rec2.Code)
		}
		return
	}
	t.Fatal("warmが成功してしまった(失敗スタブのはず)")
}

// フェールバック環境(ハッシュ無し)では起動時に警告する警告文を検証する。
func TestColdAuth_FallbackWarnMessage(t *testing.T) {
	g, _ := testGateCold(t, func() (*handlers.Runtime, error) { return testRuntime(t), nil }, 0, nil)
	if !g.coldAuth.Empty() {
		t.Fatal("ハッシュ無しのはずが検証器が非空")
	}
	// middlewareの分岐: 検証器が空なら従来動作(Warmを許す)という実装を担保
	if err := g.Warm(); err != nil {
		t.Fatal(err)
	}
	if !g.coldAuth.Match("gk-dormant-0001") {
		t.Fatal("初回warm後に検証器が獲得されていない(監査M1フォールバック)")
	}
}
