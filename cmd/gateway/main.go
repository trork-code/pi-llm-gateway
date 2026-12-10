// Command gateway はPi向けのOpenAI互換APIゲートウェイを起動する。
//
// 起動順序:
//  1. OSレベルの鍵保護を有効化(コアダンプ無効化・鍵メモリのmlock保護)
//  2. 環境変数を読む(PORT, BIND, AGE_IDENTITY_*, AGE_PASSPHRASE, TLS_* など)
//  3. secretsを復号する(age) — 失敗したら即座に起動を止める
//  4. config/models.yamlを読んで検証し、上流egress許可リストを設定する
//  5. providerごとのadapterを構築し、registryへ登録する
//  6. ルーター(chi)を組み立て、監査ログ/authミドルウェア/handlerを紐付ける
//  7. HTTPサーバーを起動してリッスンを開始する(TLS/mTLSオプション付き)
//
// 鍵の保守:
//   - `gateway -check` で起動前に鍵・configの検証ができる
//   - SIGHUP または POST /admin/reload(gatewayキー認証)で鍵とconfigを再起動なしで差し替え
//     (再読み込みに失敗した場合は旧状態を維持する fail-safe)
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/awnumar/memguard"
	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/trork-code/pi-llm-gateway/internal/apierr"
	"github.com/trork-code/pi-llm-gateway/internal/audit"
	"github.com/trork-code/pi-llm-gateway/internal/auth"
	"github.com/trork-code/pi-llm-gateway/internal/config"
	"github.com/trork-code/pi-llm-gateway/internal/handlers"
	"github.com/trork-code/pi-llm-gateway/internal/hardening"
	"github.com/trork-code/pi-llm-gateway/internal/providers"
	"github.com/trork-code/pi-llm-gateway/internal/secrets"
	"github.com/trork-code/pi-llm-gateway/internal/setup"
)

func main() {
	if len(os.Args) > 1 {
		arg1 := os.Args[1]
		switch arg1 {
		case "init", "serve", "pi":
			if err := routeNew(arg1, os.Args[2:]); err != nil {
				slog.Error("失敗しました", "error", err)
				os.Exit(1)
			}
			return
		case "keys":
			if guardHiddenCmd() {
				os.Exit(2)
			}
			if err := keysCmd(os.Args[2:]); err != nil {
				slog.Error("keysサブコマンドが失敗しました", "error", err)
				os.Exit(1)
			}
			return
		case "up":
			if guardHiddenCmd() {
				os.Exit(2)
			}
			if err := serviceCmd(opUp, os.Args[2:]); err != nil {
				slog.Error("upが失敗しました", "error", err)
				os.Exit(1)
			}
			return
		case "status":
			if err := serviceCmd(opStatus, os.Args[2:]); err != nil {
				slog.Error("statusが失敗しました", "error", err)
				os.Exit(1)
			}
			return
		case "down":
			if err := serviceCmd(opDown, os.Args[2:]); err != nil {
				slog.Error("downが失敗しました", "error", err)
				os.Exit(1)
			}
			return
		case "autostart":
			if guardHiddenCmd() {
				os.Exit(2)
			}
			if err := autostartCmd(os.Args[2:], os.Stdout); err != nil {
				slog.Error("autostartサブコマンドが失敗しました", "error", err)
				os.Exit(1)
			}
			return
		case "doctor":
			if guardHiddenCmd() {
				os.Exit(2)
			}
			code, err := doctorCmd(os.Args[2:], os.Stdout)
			if err != nil {
				slog.Error("doctorが失敗しました", "error", err)
				os.Exit(1)
			}
			os.Exit(code) // 実行結果が答え(fail>0 → 1)
		case "models":
			if guardHiddenCmd() {
				os.Exit(2)
			}
			if err := modelsCmd(os.Args[2:], os.Stdout); err != nil {
				slog.Error("modelsが失敗しました", "error", err)
				os.Exit(1)
			}
			return
		case "secrets":
			if guardHiddenCmd() {
				os.Exit(2)
			}
			if err := secretsCmd(os.Args[2:], os.Stdout); err != nil {
				slog.Error("secretsが失敗しました", "error", err)
				os.Exit(1)
			}
			return
		case "-v", "-version", "--version", "version":
			fmt.Printf("gateway (pi-llm-gateway) %s\n", appVersion)
			return
		}
		if strings.HasPrefix(arg1, "-") {
			// init系フラグ(--provider/--port/--yes等)は先に判定してinitCmdへ。
			// flag.Parseは未定義フラグで即exitするため、判定前に通さないと裸省略形が動かない
			if isInitFlag(os.Args[1:]) {
				if err := initCmd(os.Args[1:], os.Stdout); err != nil {
					slog.Error("initが失敗しました", "error", err)
					os.Exit(1)
				}
				return
			}
			// 旧来の裸フラグ経路: -check(検証のみ)
			var check bool
			flag.Usage = printMainUsage
			flag.BoolVar(&check, "check", false, "configと鍵を検証して終了する(サーバーは起動しない)")
			flag.Parse()
			if check {
				if err := run(true); err != nil {
					slog.Error("検証に失敗しました", "error", err)
					os.Exit(1)
				}
				return
			}
			printMainUsage()
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "unknown command %q — run `gateway` (no arguments) for setup, or `gateway -h`\n", arg1)
		os.Exit(2)
	}

	// 裸 gateway:
	//  - GATEWAY_SERVE=1 … 旧挙動(フォアグラウンド起動)のレガシー救済
	//  - 通常 … init/メニュー(設計§1: 公開CLIの顔は init 1つ)
	if os.Getenv("GATEWAY_SERVE") == "1" {
		if err := run(false); err != nil {
			slog.Error("gatewayの起動に失敗しました", "error", err)
			os.Exit(1)
		}
		return
	}
	if err := initCmd(nil, os.Stdout); err != nil {
		slog.Error("initが失敗しました", "error", err)
		os.Exit(1)
	}
}

// routeNew は init / serve / pi サ ブコマンドの振り分け。
func routeNew(cmd string, rest []string) error {
	switch cmd {
	case "init":
		return initCmd(rest, os.Stdout)
	case "serve":
		// 旧・裸gateway相当のフォアグラウンド起動(隠し口。OS登録(autostart)が直接実行する)
		return serveCmd(rest)
	case "pi":
		return piCmd(rest, os.Stdout)
	}
	return fmt.Errorf("unknown route %q", cmd)
}

// isInitFlag は裸フラグ列が init の省略形かを判定する。
// 非initフラグ(-check/-v以外の未知フラグ)は従来通りエラーに落とす。
func isInitFlag(args []string) bool {
	for _, tok := range args {
		tok = strings.TrimPrefix(strings.TrimPrefix(tok, "-"), "-")
		if i := strings.Index(tok, "="); i > 0 {
			tok = tok[:i]
		}
		switch tok {
		case "provider", "api-key", "model", "skip-model", "alias", "pi", "no-pi", "startup",
			"port", "bind", "runtime-dir", "yes", "y", "print-json", "quiet",
			"force", "pi-key-replace", "no-start", "h", "help":
			return true
		}
	}
	return false
}

// guardHiddenCmd は導線③: 未セットアップ環境で隠しサブコマンド(up/keys)を実行した
// 場合に案内して非ゼロ終了する。明示env(CONFIG_FILE/SECRETS_FILE)や
// 既定パスの揃った環境(開発リポジトリ・ 既存デプロイ・E2E)では false(そのまま実行)。
func guardHiddenCmd() bool {
	if setup.Guard() {
		fmt.Fprintln(os.Stderr, setup.GuardMessage)
		return true
	}
	return false
}

// appVersion はリリースバージョン。タグビルド(goreleaser)が ldflags ` -X main.appVersion={{ .Version }}`
// で焼くため、ソース既定は dev(gateway version(-v)の出力書式はそのまま。doctorの版比較も
// ソースビルド同士なら両辺 dev で一致する)。
var appVersion = "dev"

func printMainUsage() {
	fmt.Fprint(flag.CommandLine.Output(), `usage: gateway [init] | -v

  (no args)    first run: start the setup wizard
               afterwards: management menu
  init         same as bare gateway (flags available, see `+"`gateway init -h`"+`)
  -v           version

Try `+"`gateway`"+` to get started. pi: /model to pick your alias.
(Advanced/hidden commands exist for CI and scripting; they are undocumented on purpose.)
`)
	flag.PrintDefaults()
}

// appEnv は鍵とconfigの読み込みに必要な環境設定。
type appEnv struct {
	configFile  string
	secretsFile string
	passphrase  string
	decryptCmd  string // SECRETS_DECRYPT_CMD(age CLI等による復号。YubiKeyプラグイン連携)
	strictKeys  bool
	maxAgeDays  int64
	ident       identitySource
}

// identitySource は秘密鍵の取得経路。
type identitySource struct {
	kind   string // "file" / "cmd" / "env"
	file   string
	inline string
	cmd    string
}

// reloadDrainTimeout はreload時の進行リクエスト待ち上限(Zeroと同様、stream強制切断はしない)。
const reloadDrainTimeout = 30 * time.Second

func run(check bool) error {
	log := slog.Default()

	// 1. OSレベルの鍵保護
	// - コアダンプ無効化(クラッシュ時にメモリ上の鍵が残るのを防ぐ)
	// - 正常終了時にmemguardの保護メモリ(実APIキー)をすべてパージ
	defer memguard.Purge()
	if err := hardening.DisableCoreDumps(); err != nil {
		log.Warn("コアダンプの無効化に失敗しました(systemdのLimitCORE=0を推奨)", "error", err)
	}

	// 2. 環境変数(env優先、無ければ runtime dir の標準配置から補う: runtime dir 統合)
	disc, err := setup.Discover("")
	if err != nil {
		return err
	}
	if !disc.NotFound {
		log.Info("runtime dirを参照します", "dir", disc.Dir,
			"config_from_env", os.Getenv("CONFIG_FILE") != "",
			"secrets_from_env", os.Getenv("SECRETS_FILE") != "",
			"identity_from_env", os.Getenv("AGE_IDENTITY_FILE") != "" || os.Getenv("AGE_IDENTITY") != "" || os.Getenv("AGE_IDENTITY_CMD") != "")
	}
	port := envOr("PORT", "")
	if port == "" {
		port = disc.Port // setup.json > ランチャ解析(無ければ下の既定)
	}
	if port == "" {
		port = "8080"
	}
	bind := envOr("BIND", "")
	if bind == "" {
		bind = disc.Bind
	}
	if bind == "" {
		bind = "127.0.0.1" // 既定はループバックのみでリッスン
	}
	app := &appEnv{
		configFile:  envOr("CONFIG_FILE", withFallback(disc.Config, "config/models.yaml")),
		secretsFile: envOr("SECRETS_FILE", withFallback(disc.Secrets, "secrets/secrets.yaml.age")),
		passphrase:  os.Getenv("AGE_PASSPHRASE"),
		decryptCmd:  os.Getenv("SECRETS_DECRYPT_CMD"),
		strictKeys:  os.Getenv("STRICT_KEYS") != "" || check,
		maxAgeDays:  envInt("SECRETS_MAX_AGE_DAYS", 90),
	}
	if app.decryptCmd != "" {
		// 復号をage CLI等に委譲する場合、identityはコマンド側で解決される
		log.Info("secretsを外部コマンドで復号します(SECRETS_DECRYPT_CMD。YubiKeyプラグイン等に対応)")
	} else {
		var err error
		if app.ident, err = resolveIdentitySource(log, disc.Identity); err != nil {
			return err
		}
	}

	// 3〜5. ドーマント構成判定(§8 / docs/design-batch3.md §3)→ Runtime構築(通常モードのみ)
	build := func() (*handlers.Runtime, error) {
		return buildRuntime(log, app)
	}
	// serve起動時のドーマント判定: 既定はsetup.jsonのstartup=="resident"。GATEWAY_DORMANT envで上書き。
	dormant := !check && dormantFromConfig(disc.State, log)
	if dormant {
		if app.decryptCmd == "" && identityNeedsPassphrase(app.ident) {
			log.Warn("passphrase保護identityはドーマント不適合のため通常ロードへフォールバックします(§8)")
			dormant = false
		}
	}

	var rt *handlers.Runtime
	if !dormant {
		var err error
		rt, err = build()
		if err != nil {
			return err
		}
	}
	if check {
		// -checkは常時鍵を復号したビューで検証する(dormant構成でも鍵・configを確認)
		if rt == nil {
			var err error
			if rt, err = build(); err != nil {
				return err
			}
		}
		return reportCheck(log, rt, app)
	}

	// 6. ルーター組み立て: 監査ログ→auth→handler の順
	auditChain, err := audit.NewChain()
	if err != nil {
		return fmt.Errorf("監査チェーンの初期化に失敗しました: %w", err)
	}
	h := handlers.New(rt, log, auditChain) // rt==nil(ドーマントCOLD起動)を許可
	var gate *dormantGate
	if dormant {
		// 監査M1: setup.jsonに焼かれたgatewayキーのSHA-256(検証器)を取得する。
		// 古い環境・手動構成では無い(空)→ gateは従来動作へフォールバックし、
		// 初回warm後に検証器を獲得する(その旨を警告)。
		coldHashes := []string(nil)
		if d, derr := setup.ResolveDir(""); derr == nil {
			if st, err := setup.LoadState(setup.Layout(d)); err == nil && st != nil {
				coldHashes = st.GatewayKeyHashes
			}
		}
		gate = newDormantGate(h, build, log, auditChain, resolveIdleZero(log), coldHashes)
		if gate.coldAuth.Empty() {
			log.Warn("setup.json に gateway_key_hashes が無いため、ドーマントCOLD時の認証前復号は従来動作(warm→認証)にフォールバックします。`gateway` を1回実行するか `gateway keys add/set -reload` 相当で setup.json を更新すると解消されます(監査M1)")
		}
	}
	r := chi.NewRouter()
	r.Use(chimw.RequestID)
	// chimw.RealIP は使わない(監査H2): X-Real-IP等のクライアント偽装ヘッダーを
	// 接続元として信用すると、レート制限(認証失敗のIP別カウンタ)がヘッダー差し替えで
	// すり抜け、逆に他人のIPを名乗って締め出しもできる。gatewayはプロキシ越し運用を
	// 前提としないため、レート制限のclientIPはTCP接続元(RemoteAddr)のみを見る。
	r.Use(handlers.RequestLogger(log, auditChain))
	r.Use(chimw.Recoverer)

	// /healthz は認証不要(稼働・構成の確認のみ。鍵値は含めない)。
	// `gateway status` / `gateway up` や監視がgatewayキーなしで到達できる。
	r.Get("/healthz", h.Health)

	var srv *http.Server // /admin/shutdownから参照する(7で初期化)

	// 鍵とconfigの再読み込み(ホットリロード)。失敗時は旧状態を維持する。
	// ドーマントCOLD時の呼び出し(READMEのSIGHUP等)は監査H1対応として安全化:
	// gateがあれば gate.mu 経由で直列化し、COLDなら何もしない(次のwarmで新configを読む)。
	// 監査L6: 差し替えと旧Runtimeの破棄は SwapRuntime 1箇所で行われる(交差で
	// 片付け漏れが起きる経路は存在しない)。
	reload := func() error {
		if gate != nil {
			gate.mu.Lock()
			defer gate.mu.Unlock()
			if gate.cold.Load() {
				log.Info("dormant(COLD)のためreloadをスキップします(次のリクエストwarmで新configが読まれます)")
				return nil
			}
		}
		nrt, err := build()
		if err != nil {
			return err
		}
		h.SwapRuntime(nrt, reloadDrainTimeout)
		log.Info("configと鍵を再読み込みしました",
			"models", len(nrt.Config.Models),
			"recipients", nrt.Secrets.IdentityRecipients)
		return nil
	}

	// 認証必須の経路はグループに集約
	r.Group(func(authed chi.Router) {
		if gate != nil {
			// ドーマント: 認証の前にwarm(復号)。singleflightで同時多発は待ち合流(§8)
			authed.Use(gate.middleware())
		}
		authed.Use(auth.MiddlewareConfig(h.GatewayKeys, int(envInt("AUTH_MAX_FAILURES", 20)), time.Minute))
		authed.Post("/v1/chat/completions", h.ChatCompletions)
		authed.Get("/v1/models", h.Models)

		// 管理系(/admin/*)はループバック接続のみに許可する(監査L1)。
		// gatewayキーだけで管理操作を許すとLAN公開時にクライアントがサーバーを
		// 落とせる。gatewayはローカルサーバーを想定しているため、管理は同一マシンから
		// のみ受け付ける(gateway down/keys -reloadも同一挙動: 非loopback BIND構成は
		// doctorが警告する)。
		adminGuard := adminLoopbackGuard(log)
		authed.Group(func(admin chi.Router) {
			admin.Use(adminGuard)
			admin.Post("/admin/reload", func(w http.ResponseWriter, _ *http.Request) {
				if err := reload(); err != nil {
					apierr.Write(w, http.StatusInternalServerError, err.Error(), "api_error", "reload_failed")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"status": "reloaded"})
			})

			// 安全停止: 稼働中リクエスト完了後に閉じる(graceful shutdown)。
			// `gateway down` がこの経路を使う。
			admin.Post("/admin/shutdown", func(w http.ResponseWriter, _ *http.Request) {
				log.Info("admin/shutdownを受信しました: 稼働中リクエスト完了後に停止します")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"status": "shutting_down"})
				if srv != nil {
					go func() {
						time.Sleep(300 * time.Millisecond) // レスポンス送信の完了を待つ
						sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
						defer cancel()
						_ = srv.Shutdown(sctx)
					}()
				}
			})
		})
	})

	// 7. HTTPサーバー起動(TLS/mTLSオプション付き, graceful shutdown付き)
	tlsCert := os.Getenv("TLS_CERT")
	tlsKeyFile := os.Getenv("TLS_KEY")
	if tlsCert != "" && tlsKeyFile == "" {
		return errors.New("TLS_CERT が設定されていますが TLS_KEY が未設定です")
	}
	srv = &http.Server{
		Addr:              net.JoinHostPort(bind, port),
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second, // keep-alive接続の掃当(監査L3)
		// ReadTimeout/WriteTimeoutは意図的に設定しない(LLMのstream応答は長時間に及ぶ。
		// ボディ読み込みはmaxBodyBytesで、書込みはクライアント切断で保護済み)。
	}
	if tlsCert != "" {
		tlsCfg, err := buildTLSConfig(os.Getenv("MTLS_CA"))
		if err != nil {
			return err
		}
		srv.TLSConfig = tlsCfg
		log.Info("TLSを有効化します", "mtls", os.Getenv("MTLS_CA") != "")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for sig := range sigCh {
			if sig == syscall.SIGHUP {
				log.Info("SIGHUPを受信しました: 鍵とconfigを再読み込みします")
				if err := reload(); err != nil {
					log.Error("再読み込みに失敗しました(旧状態を維持します)", "error", err)
				}
				continue
			}
			log.Info("シャットダウン要求を受信しました")
			sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = srv.Shutdown(sctx)
			return
		}
	}()

	scheme := "http"
	if tlsCert != "" {
		scheme = "https"
	}
	if gate != nil {
		gate.StartIdleZero(time.Second)
		log.Info("READY: gatewayをドーマント待機で起動しました(鍵は初回リクエストで復号)",
			"url", scheme+"://"+displayHost(bind)+":"+port+"/v1",
			"tls", tlsCert != "",
			"dormant", true,
			"idle_zero_minutes", fmt.Sprintf("%g", gate.idle.Minutes()),
			"hint", "状態は gateway status / /healthz(dormant:true)。gateway keys等のCLI操作はwarmを通さずsecretsを直接復号します")
	} else {
		log.Info("READY: gatewayを起動しました",
			"url", scheme+"://"+displayHost(bind)+":"+port+"/v1",
			"tls", tlsCert != "",
			"default_model", rt.Config.DefaultModel,
			"models", aliasSummary(rt.Config, 6),
			"recipients", rt.Secrets.IdentityRecipients,
			"hint", "pi側でモデルを選択して利用。状態は gateway status で確認")
	}
	var serveErr error
	if tlsCert != "" {
		serveErr = srv.ListenAndServeTLS(tlsCert, tlsKeyFile)
	} else {
		serveErr = srv.ListenAndServe()
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	// 停止後に鍵の残存を最小化(ベストエフォート。memguard.Purgeが保護メモリも掃除する)。
	// ドーマントCOLD時はRuntimeがnilなので何も消すものが無い(監査H1: panic解消)。
	// ObserveSession: refsを取ってからZeroする(M2: Zero中の破棄と競合しない)。
	if sess := h.ObserveSession(); sess.RuntimeOrNil() != nil {
		rt := sess.RuntimeOrNil()
		if rt.Secrets != nil {
			rt.Secrets.Zero()
		}
		sess.Release() // refsを戻す
	}
	return nil
}

// buildRuntime はconfig・鍵・adapterを組み立て、不変スナップショットを返す。
// 起動時とホットリロードの両方で同じ経路を使う。
func buildRuntime(log *slog.Logger, app *appEnv) (*handlers.Runtime, error) {
	// LoadAllowEmpty: ウィザードの --skip-model(--skipモデル未登録)環境では models が
	// 空のまま稼働する(待ち受けのみ。未知モデルのリクエストは400)。空でなければ
	// 通常の Validate と同一の検査が行われる。
	cfg, err := config.LoadAllowEmpty(app.configFile)
	if err != nil {
		return nil, fmt.Errorf("configの読み込みに失敗しました: %w", err)
	}

	// 上流egress許可リスト: 実キーが送られる先を設定済みproviderのドメインに限定する
	if err := applyEgressAllowlist(log, cfg); err != nil {
		return nil, err
	}

	opts := secrets.LoadOptions{
		EncryptedPath:  app.secretsFile,
		Passphrase:     app.passphrase,
		DecryptCommand: app.decryptCmd,
	}
	if app.decryptCmd == "" {
		idSrc, closeFn, err := app.ident.open()
		if err != nil {
			return nil, err
		}
		if closeFn != nil {
			defer closeFn()
		}
		opts.Identity = idSrc
	}

	sec, err := secrets.Load(opts)
	if err != nil {
		return nil, fmt.Errorf("secretsの復号に失敗しました: %w", err)
	}

	keys := sec.AllGatewayKeys()
	if len(keys) == 0 {
		return nil, errors.New("secretsに gateway_key / gateway_keys がありません")
	}
	log.Info("secretsを復号しました",
		"recipients", sec.IdentityRecipients,
		"gateway_keys", len(keys))

	reg := providers.NewRegistry()
	var missing []string
	for name, pc := range cfg.Providers {
		key := sec.APIKeys[name]
		if key == "" {
			missing = append(missing, name)
		}
		switch name {
		case providers.ProviderOpenAI:
			reg.Register(providers.NewOpenAI(pc.BaseURL, key))
		case providers.ProviderOllamaCloud:
			reg.Register(providers.NewOllamaCloud(pc.BaseURL, key))
		case providers.ProviderAnthropic:
			reg.Register(providers.NewAnthropic(pc.BaseURL, key))
		case providers.ProviderOpenRouter:
			reg.Register(providers.NewOpenRouter(pc.BaseURL, key))
		case providers.ProviderGroq:
			reg.Register(providers.NewGroq(pc.BaseURL, key))
		case providers.ProviderNVIDIA:
			reg.Register(providers.NewNVIDIA(pc.BaseURL, key))
		default:
			return nil, fmt.Errorf("未知のprovider %q がconfigにあります", name)
		}
	}
	if len(missing) > 0 {
		msg := fmt.Sprintf("api_keys に実キーがありません: %s", strings.Join(missing, ", "))
		if app.strictKeys {
			return nil, errors.New(msg + "(STRICT_KEYS=1 が有効のため起動を中止します)")
		}
		log.Warn(msg + "(該当providerへのリクエストは失敗します)")
	}
	warnSecretsAge(log, app.secretsFile, app.maxAgeDays)

	return &handlers.Runtime{
		Config:      cfg,
		Registry:    reg,
		Secrets:     sec,
		GatewayKeys: keys,
	}, nil
}

// applyEgressAllowlist は上流接続を設定済みbase_urlのドメインに限定する。
// 実APIキーがAuthorizationヘッダで送られる先を、意図したプロバイダーだけに絞る。
func applyEgressAllowlist(log *slog.Logger, cfg *config.Config) error {
	if envOr("EGRESS_ALLOWLIST", "1") == "0" {
		log.Warn("上流egress許可リストを無効化しました(EGRESS_ALLOWLIST=0)")
		_ = providers.SetEgressAllowlist(nil)
		return nil
	}
	hosts := make([]string, 0, len(cfg.Providers))
	for name, pc := range cfg.Providers {
		u, err := url.Parse(pc.BaseURL)
		if err != nil {
			return fmt.Errorf("provider %q のbase_url解析に失敗(%s): %w", name, pc.BaseURL, err)
		}
		if u.Hostname() == "" {
			return fmt.Errorf("provider %q のbase_urlにホストがありません(%s)", name, pc.BaseURL)
		}
		hosts = append(hosts, u.Hostname())
	}
	if err := providers.SetEgressAllowlist(hosts); err != nil {
		return err
	}
	log.Info("上流egress許可リストを有効化しました", "hosts", hosts)
	return nil
}

// resolveIdentitySource は秘密鍵の取得経路を環境変数から決める。
// ファイル/環境変数/コマンド実行の3系統で、重複指定は曖昧さ回避のため拒否する。
// いずれのenvも無い場合のみ、runtime dir の secrets/identity.txt(runtimeIdentity)を
// ファイル経路のフォールバックとして採用する(runtime dir 統合)。
func resolveIdentitySource(log *slog.Logger, runtimeIdentity string) (identitySource, error) {
	file := os.Getenv("AGE_IDENTITY_FILE")
	inline := os.Getenv("AGE_IDENTITY")
	cmd := os.Getenv("AGE_IDENTITY_CMD")

	var found []string
	if file != "" {
		found = append(found, "AGE_IDENTITY_FILE")
	}
	if inline != "" {
		found = append(found, "AGE_IDENTITY")
	}
	if cmd != "" {
		found = append(found, "AGE_IDENTITY_CMD")
	}
	if len(found) == 0 {
		if runtimeIdentity != "" {
			log.Info("秘密鍵をruntime dirから発見します", "file", runtimeIdentity)
			return identitySource{kind: "file", file: runtimeIdentity}, nil
		}
		return identitySource{}, errors.New("環境変数 AGE_IDENTITY_FILE / AGE_IDENTITY / AGE_IDENTITY_CMD のいずれかを設定してください(age秘密鍵を指定してください)")
	}
	if len(found) > 1 {
		return identitySource{}, fmt.Errorf("秘密鍵の指定が重複しています: %s(1つだけ指定してください)", strings.Join(found, ", "))
	}

	switch found[0] {
	case "AGE_IDENTITY_FILE":
		log.Info("秘密鍵をファイルから読み込みます", "file", file, "passphrase_protected", os.Getenv("AGE_PASSPHRASE") != "")
		return identitySource{kind: "file", file: file}, nil
	case "AGE_IDENTITY_CMD":
		log.Info("秘密鍵をAGE_IDENTITY_CMDで取得します(シークレットマネージャ経由を想定)")
		return identitySource{kind: "cmd", cmd: cmd}, nil
	default:
		log.Info("秘密鍵を環境変数から読み込みます(シークレットマネージャ経由を想定)")
		return identitySource{kind: "env", inline: inline}, nil
	}
}

// open は秘密鍵を読み取り可能な状態にしてio.Readerを返す。
// 再読み込みのたびに呼ばれるため、シークレットマネージャ経由(cmd)は都度最新の鍵を取得する。
func (s identitySource) open() (io.Reader, func(), error) {
	switch s.kind {
	case "file":
		if err := hardening.CheckOwnerOnly(s.file); err != nil {
			return nil, nil, err
		}
		f, err := os.Open(s.file)
		if err != nil {
			return nil, nil, fmt.Errorf("age秘密鍵を開けません(%s): %w", s.file, err)
		}
		return f, func() { _ = f.Close() }, nil
	case "cmd":
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		r, err := secrets.IdentityCommand(ctx, s.cmd)
		if err != nil {
			cancel()
			return nil, nil, err
		}
		return r, cancel, nil
	case "env":
		return strings.NewReader(s.inline), func() {}, nil
	default:
		return nil, nil, fmt.Errorf("未知のidentityソース: %s", s.kind)
	}
}

// reportCheck は検証結果だけを報告して終了する(-checkモード)。
func reportCheck(log *slog.Logger, rt *handlers.Runtime, app *appEnv) error {
	ageDays := int64(-1)
	if info, err := os.Stat(app.secretsFile); err == nil {
		ageDays = int64(time.Since(info.ModTime()).Hours() / 24)
	}
	log.Info("check結果: 検証OK",
		"models", len(rt.Config.Models),
		"providers", len(rt.Config.Providers),
		"recipients", rt.Secrets.IdentityRecipients,
		"secrets_file_age_days", ageDays,
		"strict_keys", app.strictKeys,
	)
	warnSecretsAge(log, app.secretsFile, app.maxAgeDays)
	return nil
}

// warnSecretsAge はsecretsファイルがローテーション期間を過ぎていたら警告する。
func warnSecretsAge(log *slog.Logger, path string, maxAgeDays int64) {
	if maxAgeDays <= 0 {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	days := int64(time.Since(info.ModTime()).Hours() / 24)
	if days > maxAgeDays {
		log.Warn("secretsファイルが古くなっています。ローテーションを検討してください",
			"age_days", days,
			"threshold_days", maxAgeDays,
			"hint", "bash scripts/rotate-secrets.sh <recipient>")
	}
}

// buildTLSConfig はTLS(必要ならmTLS)の設定を組み立てる。
// MTLS_CAが指定された場合、そのCAが署名したクライアント証明書を持つ接続のみ許可する。
func buildTLSConfig(clientCAFile string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if clientCAFile == "" {
		return cfg, nil
	}
	caPEM, err := os.ReadFile(clientCAFile)
	if err != nil {
		return nil, fmt.Errorf("クライアントCA証明書を読めません(%s): %w", clientCAFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("クライアントCA証明書の形式が不正です(%s)", clientCAFile)
	}
	cfg.ClientCAs = pool
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	return cfg, nil
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// withFallback は発見値(空なら従来既定)を返す。envOrの後段で使う。
func withFallback(found, def string) string {
	if strings.TrimSpace(found) != "" {
		return found
	}
	return def
}

// adminLoopbackGuard は管理エンドポイント(/admin/*)への非ループバック接続を403で
// 拒否するミドルウェア(監査L1)。gatewayはローカルサーバー前提のため管理は同一マシンから
// のみ受け付ける。テストからも検証できるようパッケージ関数に切り出している。
func adminLoopbackGuard(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			ip := host
			if err != nil {
				ip = r.RemoteAddr
			}
			addr := net.ParseIP(ip)
			if addr == nil || !addr.IsLoopback() {
				if log != nil {
					log.Warn("管理エンドポイントへの非ループバック接続を拒否しました", "remote", ip, "path", r.URL.Path)
				}
				apierr.Write(w, http.StatusForbidden,
					"admin endpoints are only available from localhost",
					"invalid_request_error", "admin_loopback_only")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func envInt(key string, def int64) int64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

// displayHost は表示用URLのホストを整える(0.0.0.0や空は127.0.0.1扱い)。
func displayHost(bind string) string {
	if bind == "" || bind == "0.0.0.0" || bind == "::" {
		return "127.0.0.1"
	}
	return bind
}

// aliasSummary はエイリアス一覧を "alias→provider/model" 形式で並べる(上限で丸める)。
func aliasSummary(cfg *config.Config, limit int) string {
	type entry struct{ alias, line string }
	entries := make([]entry, 0, len(cfg.Models))
	for alias, mc := range cfg.Models {
		entries = append(entries, entry{alias, alias + "->" + mc.Provider + "/" + mc.Model})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].alias < entries[j].alias })
	var parts []string
	for i, e := range entries {
		if i == limit {
			parts = append(parts, fmt.Sprintf("+%d", len(entries)-limit))
			break
		}
		parts = append(parts, e.line)
	}
	return strings.Join(parts, " | ")
}
