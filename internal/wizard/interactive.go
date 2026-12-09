package wizard

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"strconv"

	"filippo.io/age"

	"github.com/trork-code/pi-llm-gateway/internal/ops"
	"github.com/trork-code/pi-llm-gateway/internal/secrets"
	"github.com/trork-code/pi-llm-gateway/internal/setup"
)

// RunInteractive は初回ウィザード(§2.1、5問)を回し、runSetup を呼ぶ。
// 戻り値の startNow は「今すぐ gateway up を起動するか」(cmd層が serviceUp を呼ぶ)。
func RunInteractive(app Options, stdin io.Reader, stdout io.Writer) (*Summary, bool, error) {
	in := bufio.NewReader(stdin)
	fmt.Fprintln(stdout, "Gateway is not set up on this machine.")
	if !askYes(in, stdout, "Start setup now?", true) {
		return nil, false, ErrAborted
	}

	// [1/5] provider
	prov, ok := askProvider(in, stdout)
	if !ok {
		return nil, false, ErrAborted
	}
	app.Provider = prov.ID

	// [2/5] API key
	spec, ok := askAPIKey(in, stdout, prov)
	if !ok {
		return nil, false, ErrAborted
	}
	app.APIKeySpec = spec

	// [3/5] model(pi id = 実モデル名の新規約。エイリアス質問は廃止)
	fmt.Fprintln(stdout, "\n[3/5] The model id in pi is the model name itself.")
	fmt.Fprintln(stdout, "  (type `skip` to set up keys/daemon only — add models later from the menu)")
	// キー確定前でも一覧が取れるprovider(ollamacloud)は鍵無しで、それ以外は
	// env:検知/入力済みキーの解決を試みてカタログを提示する(取れなければ手入力)
	probeKey := ""
	if spec, rerr := ResolveAPIKeySource(app.APIKeySpec, strings.NewReader("")); rerr == nil {
		probeKey = spec
	}
	model, ok := askModel(in, stdout, prov, probeKey)
	if !ok {
		return nil, false, ErrAborted
	}
	app.SkipModel = model == ""
	app.Model, app.Alias = model, ""

	// [4/5] pi登録(モデル未登録なら案内のみ。pi idが無いので登録できるものがない)
	if app.SkipModel {
		app.Pi = false
		fmt.Fprintln(stdout, "\n[4/5] skipped: pi registration needs at least one model (use menu 4 after adding one).")
	} else if !askYes(in, stdout, fmt.Sprintf("[4/5] Register the `gateway` provider in pi (%s)?", piModelsPath()), true) {
		app.Pi = false
	} else {
		app.Pi = true
	}

	// [5/5] 起動方式
	startup, ok := askStartup(in, stdout)
	if !ok {
		return nil, false, ErrAborted
	}
	app.Startup = startup
	app.AutoInstall = true // 対話ウィザードのみOS登録を実行(非対話は案内のみ)

	sum, err := RunSetup(app, stdout)
	if err != nil {
		return nil, false, err
	}
	PrintSummary(sum, stdout)

	// 稼働(手動ランチャ経由)。ここは対話のみ: --yes 時はcmd層が自動起動する
	startNow := askYes(in, stdout, "Start the gateway now? (`gateway up` — idempotent)", true)
	return sum, startNow, nil
}

// PrintSummary は完了サマリの対話表示(cmd層の非対話モードでも使う)。
// バッチ3(design-batch3.md §6): startupの1行は実際に走るものを示し、「alias」語は使わない
// (pi id=実モデル名。PR#1指摘)。
func PrintSummary(sum *Summary, w io.Writer) {
	fmt.Fprintln(w, "──────────────────────────────────────────────")
	fmt.Fprintln(w, "Setup complete.")
	fmt.Fprintf(w, "  runtime dir : %s\n", sum.RuntimeDir)
	fmt.Fprintf(w, "  provider    : %s (gateway key fp %s, encrypted)\n", sum.Provider, sum.GatewayKeyFP)
	if sum.Model == "" {
		fmt.Fprintln(w, "  model       : (skipped — no model registered yet)")
		fmt.Fprintln(w, "  add later   : run `gateway` (menu 1) when you know which model to use")
	} else {
		fmt.Fprintf(w, "  model       : %s (pi /model id = the same model name)\n", sum.Model)
	}
	fmt.Fprintf(w, "  base url    : %s\n", sum.BaseURL)
	if sum.Model != "" {
		if sum.PiRegistered {
			fmt.Fprintf(w, "  pi          : registered (%d alias models written to models.json)\n", sum.PiModels)
		} else {
			fmt.Fprintln(w, "  pi          : skipped (register anytime with menu item 4)")
		}
	}
	if sum.Startup == "resident" {
		fmt.Fprintf(w, "  startup     : resident - login autostart runs `%s serve` (dormant: keys load on first request)\n", filepath.Join(sum.RuntimeDir, "bin", binName()))
		fmt.Fprintln(w, "Gateway stays resident at login. Manual start: `gateway serve`.")
	} else {
		fmt.Fprintf(w, "  startup     : manual - start when needed with `gateway serve` (or the legacy up.cmd/up.sh)\n")
		fmt.Fprintln(w, "Gateway starts with: `gateway serve`, or up.cmd/up.sh in the runtime dir.")
	}
	if sum.Model != "" {
		fmt.Fprintln(w, "In pi: /model -> select the model. If pi was already open, reopen /model to reload models.json.")
	}
}

// binName はOS別の実行バイナリ名(gateway / gateway.exe)。
func binName() string {
	if runtime.GOOS == "windows" {
		return "gateway.exe"
	}
	return "gateway"
}

// --- 設問ヘルパ ------------------------------------------------------------

func askProvider(in *bufio.Reader, out io.Writer) (Provider, bool) {
	if p, found := DetectEnv(os.Getenv); found {
		fmt.Fprintf(out, "\nFound %s in your environment.\n", p.EnvVar)
		if askYes(in, out, fmt.Sprintf("Use provider %s?", p.ID), true) {
			return p, true
		}
	}
	fmt.Fprintln(out, "\nWhich provider do you want to use?")
	n := 0
	idx := []Provider(nil)
	for _, p := range Catalog() {
		if p.Disabled {
			continue
		}
		n++
		fmt.Fprintf(out, "  %d) %-12s %s\n", n, p.ID, p.Title)
		idx = append(idx, p)
	}
	for {
		line := askLine(in, out, "Choose [1]", "1")
		if line == "" {
			return idx[0], true
		}
		if v, ok := pickNumber(line, len(idx)); ok {
			return idx[v-1], true
		}
		if id, ok := Look(line); ok && !id.Disabled {
			return id, true
		}
		fmt.Fprintf(out, "  choose 1-%d or a provider id (%s)\n", len(idx), strings.Join(EnabledIDs(), ", "))
	}
}

func askAPIKey(in *bufio.Reader, out io.Writer, prov Provider) (string, bool) {
	fmt.Fprintln(out, "")
	fmt.Fprintf(out, "Provide the API key for %s (%s).\n", prov.ID, prov.Title)
	fmt.Fprintf(out, "  Paste the key, or type `env:%s`, `file:PATH`, or `-` then Enter to read stdin.\n", prov.EnvVar)
	if prov.Note != "" {
		fmt.Fprintf(out, "  note: %s\n", prov.Note)
	}
	for {
		line, ok := readLine(in, out, "> ")
		if !ok {
			return "", false
		}
		if _, err := ResolveAPIKeySource(line, in); err == nil {
			return line, true
		} else {
			fmt.Fprintf(out, "  %v\n", err)
			if line == "" {
				return "", false
			}
		}
	}
}

// askModel は実モデル名を1問だけ尋ねる(pi id = 実モデル名の新規約)。
// header は呼び出し側の番号付き見出し(初回ウィザード [3/5]、メニュー [2/3] など)。
// 戻り値が ""(空)になるのは skip 指定時のみ(ウィザードはモデル登録せずkeys/デーモンだけ
// 整える。メニューは中断扱い)。既定値は提案モデル(prov.Suggest)。
// 上流カタログが取得できた場合は候補(人気/無料/新着)を先に提示する(監査推奨UX)。
// 取得できない場合(ネット不通・非200等)は静かに従来の手入力へフォールバックする。
func askModel(in *bufio.Reader, out io.Writer, prov Provider, apiKey string) (string, bool) {
	if apiKey != "" || prov.ID == "ollamacloud" { // ollamacloudは鍵無しで一覧が取れる
		if m, ok := askModelCatalog(in, out, prov, apiKey); ok {
			return m, true
		}
		fmt.Fprintln(out, "  (upstream catalog unavailable — type the model name manually)")
	}
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, fmt.Sprintf("  Model [%s]: ", prov.Suggest))
	return askModelPlain(in, out, prov)
}

// askModelPlain は従来の単発質問(既定=プロバイダーの提案値)。skipは明示トークンのみ。
func askModelPlain(in *bufio.Reader, out io.Writer, prov Provider) (string, bool) {
	model, ok := readLineDefault(in, out, fmt.Sprintf("  Model [%s]: ", prov.Suggest), prov.Suggest)
	if !ok {
		return "", false
	}
	model = strings.TrimSpace(model)
	if strings.EqualFold(model, "skip") {
		return "", true // 明示skip(空Enterは既定値を採るため、skipは明示トークンのみ)
	}
	return model, true
}

// catalogMax は候補として並べる最大件数(多いプロバイダーは上位のみ+検索口で補う)。
const catalogMax = 20

// askModelCatalog は上流一覧から候補を提示して選ばせる。
// 入力: 1-20 番号 / f(free: 無料モデルのみ, pricing対応provider) / s(検索) /
// 手入力(そのままモデル名扱い) / skip(明示) / 空Enter=既定(Suggest)。
// 一覧が取れない・空の場合は false を返す(呼び出し側がフォールバック)。
func askModelCatalog(in *bufio.Reader, out io.Writer, prov Provider, apiKey string) (string, bool) {
	impl := listUpstreamImpl
	if impl == nil {
		impl = ListUpstreamModels
	}
	models, err := impl(prov.BaseURL, apiKey, catalogFetchTimeout)
	if err != nil {
		return "", false
	}
	// 既定のSuggestが一覧に無い(古い提案)場合は冒頭に追加しておく
	suggest := prov.Suggest
	if suggest != "" {
		found := false
		for _, m := range models {
			if m.ID == suggest {
				found = true
				break
			}
		}
		if !found {
			models = append([]UpstreamModel{{ID: suggest, Popular: true}}, models...)
		}
	}

	hasFree := false
	for _, m := range models {
		if m.Free {
			hasFree = true
			break
		}
	}

	fmt.Fprintln(out, "")
	fmt.Fprintf(out, "  Available models on %s (%d shown):\n", prov.Title, min(len(models), catalogMax))
	for i, m := range models {
		if i >= catalogMax {
			break
		}
		tag := ""
		if hasFree && m.Free {
			tag = "  [free]"
		} else if m.Popular {
			tag = "  [popular]"
		}
		fmt.Fprintf(out, "  %2d) %-40s%s\n", i+1, m.ID, tag)
	}
	fmt.Fprintln(out, "  pick a number, or: f=free only, p=popular only, s=search, or type the model name")
	fmt.Fprintln(out, "  (Enter = default, skip = set up without a model)")

	// 表示中の候補(番号の照合先)。直前の f/p/s 表示が優先され、なければ全体。
	view := models
	// 検索中も候補表示を回すための内側ループ。返すのは1回。
	for {
		line, ok := readLine(in, out, "> ")
		if !ok {
			return "", false
		}
		line = strings.TrimSpace(line)
		switch {
		case line == "":
			return suggest, true // 空Enter=既定
		case strings.EqualFold(line, "skip"):
			return "", true
		case strings.EqualFold(line, "s"):
			// 検索: 部分一致の先頭 catalogMax 件を再表示
			fmt.Fprintf(out, "  search: ")
			ql, _ := readLine(in, out, "")
			ql = strings.ToLower(strings.TrimSpace(ql))
			if ql != "" {
				var hits []UpstreamModel
				for _, m := range models {
					if strings.Contains(strings.ToLower(m.ID), ql) {
						hits = append(hits, m)
					}
				}
				fmt.Fprintf(out, "  %d match(es):\n", len(hits))
				for i, m := range hits {
					if i >= catalogMax {
						break
					}
					tag := ""
					if hasFree && m.Free {
						tag = "  [free]"
					}
					fmt.Fprintf(out, "  %2d) %-40s%s\n", i+1, m.ID, tag)
				}
				view = hits
			} else {
				view = models
			}
			continue
		case strings.EqualFold(line, "f"):
			if !hasFree {
				fmt.Fprintln(out, "  (no free pricing info from this provider — listing all)")
				continue
			}
			fmt.Fprintln(out, "  Free models:")
			n := 0
			for _, m := range models {
				if !m.Free {
					continue
				}
				n++
				if n > catalogMax {
					break
				}
				fmt.Fprintf(out, "  %2d) %s\n", n, m.ID)
			}
			view = freeOf(models)
			continue
		case strings.EqualFold(line, "p"):
			fmt.Fprintln(out, "  Popular models:")
			n := 0
			pops := popularOf(models)
			for _, m := range pops {
				if n+1 > catalogMax {
					break
				}
				n++
				tag := ""
				if hasFree && m.Free {
					tag = "  [free]"
				}
				fmt.Fprintf(out, "  %2d) %-40s%s\n", n, m.ID, tag)
			}
			if n == 0 {
				fmt.Fprintln(out, "  (popularity data unavailable for this provider)")
			}
			view = pops
			continue
		}
		if v, ok := pickNumber(line, catalogMax); ok {
			if v <= len(view) {
				fmt.Fprintf(out, "  selected: %s\n", view[v-1].ID)
				return view[v-1].ID, true
			}
			fmt.Fprintf(out, "  number out of range (1-%d)\n", len(view))
			continue
		}
		// それ以外は手入力とみなす(上流検証は後の verifyUpstream が担う)
		if !strings.Contains(line, ":") && !strings.Contains(line, "/") && !strings.Contains(line, ".") {
			fmt.Fprintf(out, "  unknown choice (number / f / p / s / model name / skip)\n")
			continue
		}
		return line, true
	}
}

// freeOf / popularOf はフィルタ表示用の部分一覧(順序は入力のまま)。
func freeOf(all []UpstreamModel) []UpstreamModel {
	out := make([]UpstreamModel, 0, len(all))
	for _, m := range all {
		if m.Free {
			out = append(out, m)
		}
	}
	return out
}

func popularOf(all []UpstreamModel) []UpstreamModel {
	out := make([]UpstreamModel, 0, len(all))
	for _, m := range all {
		if m.Popular {
			out = append(out, m)
		}
	}
	return out
}

// min は2整数の小さい方(ビルド対象Goのバージョン互換のため自前定義)。
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// askStartup は[5/5] 起動方式の設問(バッチ3: resident推奨=OS登録でdormant常駐)。
func askStartup(in *bufio.Reader, out io.Writer) (string, bool) {
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "[5/5] How should the gateway start?")
	fmt.Fprintln(out, "  1) Auto-start at login + dormant mode (recommended when available)")
	fmt.Fprintln(out, "     (resident keeps a `gateway serve` process running, decrypts keys on first request)")
	fmt.Fprintln(out, "  2) Start manually when you need it (`gateway serve` / legacy up.cmd)")
	for {
		line, ok := readLineDefault(in, out, "Choose [1]: ", "1")
		if !ok {
			return "", false
		}
		switch strings.TrimSpace(line) {
		case "1", "":
			return "resident", true
		case "2":
			return "manual", true
		default:
			fmt.Fprintln(out, "  choose 1 or 2")
		}
	}
}

func askYes(in *bufio.Reader, out io.Writer, prompt string, defY bool) bool {
	suffix := " [Y/n]"
	if !defY {
		suffix = " [y/N]"
	}
	for {
		line, ok := readLineDefault(in, out, prompt+suffix+": ", "")
		if !ok {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "", "y", "yes":
			return defY
		case "n", "no":
			return !defY
		default:
			fmt.Fprintln(out, "  answer y or n")
		}
	}
}

func askLine(in *bufio.Reader, out io.Writer, prompt, def string) string {
	line, _ := readLineDefault(in, out, prompt+": ", def)
	return strings.TrimSpace(line)
}

func pickNumber(s string, max int) (int, bool) {
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil || n < 1 || n > max {
		return 0, false
	}
	return n, true
}

func readLine(in *bufio.Reader, out io.Writer, prompt string) (string, bool) {
	fmt.Fprint(out, prompt)
	line, err := in.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		if errors.Is(err, io.EOF) {
			return "", false
		}
	}
	return strings.TrimRight(line, "\r\n"), true
}

func readLineDefault(in *bufio.Reader, out io.Writer, prompt, def string) (string, bool) {
	line, ok := readLine(in, out, prompt)
	if !ok {
		return "", false
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return def, true
	}
	return line, true
}

// --- メニュー(再実行、§2.2の初期形 1/2/4/q) ---------------------------------

// MenuLoop はセットアップ済み環境で裸 gateway / init を実行したときの対話ループ。
func MenuLoop(stdin io.Reader, stdout io.Writer) error {
	paths, _, _, err := runtimeFromEnv()
	if err != nil {
		return err
	}
	syncManualState(paths, stdout)
	fmt.Fprintln(stdout, "Managing your gateway. Type a number, or q to quit.")
	for {
		sum := currentSummary(paths)
		fmt.Fprintln(stdout, "")
		fmt.Fprintf(stdout, "  1) Add a model            (a stored provider key is reused; only new providers ask for one)\n")
		fmt.Fprintf(stdout, "  2) Replace a provider API key\n")
		fmt.Fprintf(stdout, "  3) Set default model / remove a model\n")
		fmt.Fprintf(stdout, "  4) Register pi (models.json) again\n")
		fmt.Fprintf(stdout, "  5) Startup / autostart    (register `gateway serve` with the OS; login-resident + dormant)\n")
		fmt.Fprintf(stdout, "  6) Run diagnostics (doctor)\n")
		fmt.Fprintf(stdout, "  q) Quit\n")
		if !sum.Empty {
			fmt.Fprintf(stdout, "  current: %s / providers=%v / default=%s / running=%s\n",
				sum.Dir, sum.Providers, sum.DefaultModel, sum.Running)
		}
		in := bufio.NewReader(stdin)
		line, ok := readLineDefault(in, stdout, "> ", "q")
		if !ok {
			return nil
		}
		switch strings.TrimSpace(line) {
		case "1":
			if err := menuAddModel(paths, in, stdout); err != nil {
				if errors.Is(err, ErrAborted) {
					continue
				}
				fmt.Fprintf(stdout, "error: %v\n", err)
			}
		case "2":
			if err := menuReplaceKey(paths, in, stdout); err != nil {
				if errors.Is(err, ErrAborted) {
					continue
				}
				fmt.Fprintf(stdout, "error: %v\n", err)
			}
		case "3":
			if err := menuManageModels(paths, in, stdout); err != nil {
				if errors.Is(err, ErrAborted) {
					continue
				}
				fmt.Fprintf(stdout, "error: %v\n", err)
			}
		case "4":
			if err := menuPiRegister(paths, stdout); err != nil {
				fmt.Fprintf(stdout, "error: %v\n", err)
			}
		case "5":
			if err := menuStartup(paths, in, stdout); err != nil {
				if errors.Is(err, ErrAborted) {
					continue
				}
				fmt.Fprintf(stdout, "error: %v\n", err)
			}
		case "6":
			if err := menuDoctor(paths, stdout); err != nil {
				fmt.Fprintf(stdout, "error: %v\n", err)
			}
		case "", "q", "quit", "exit":
			return nil
		default:
			fmt.Fprintln(stdout, "  unknown choice (1 / 2 / 3 / 4 / 5 / 6 / q)")
		}
	}
}

// MenuRuntime はメニュー/隠しCLIが前提とする環境(runtime paths + secrets + recipient)を公開版で。
// MenuRuntime は runtimeFromEnv のエクスポート版(cmd層の隠しCLIからも使う)。
func MenuRuntime() (setup.Paths, *secrets.Secrets, string, error) { return runtimeFromEnv() }

// syncManualState は setup.json 無しの既存環境(wizard以前の手動構築)をメニュー入口で棚卸しする。
// setup.json を生成(doctor [1])+ 実行中CLIをruntime binへ自己コピー(doctor [9] 版差)する。
// 既に setup.json がある場合(=ウィザード所有)は何もしない。起動値(PORT/BIND)はランチャ側の
// 情報が優先のため、ここでは書かない(doctorがsetup.json無し時と同じくランチャ解析にフォールバック)。
func syncManualState(paths setup.Paths, out io.Writer) {
	if st, _ := setup.LoadState(paths); st != nil {
		return
	}
	if !setup.IsComplete(paths, nil) {
		return
	}
	st := &setup.State{Startup: "manual", IdentityMode: "file"}
	if provs, err := configProviders(paths.Config); err == nil {
		st.Providers = provs
	}
	st.Aliases = configAliases(paths.Config)
	if f, err := readYAMLAliases(paths.Config); err == nil {
		st.DefaultModel = f.DefaultModel
	}
	if _, err := os.Stat(piModelsPath()); err == nil {
		st.PiRegistered = true
	}
	changed := false
	if note, err := setup.SelfCopy(paths); err == nil && note != "" {
		fmt.Fprintln(out, " "+note)
		changed = true
	}
	if err := setup.SaveState(paths, st); err != nil {
		return // 棚卸しの失敗は致命ではない(次回再実行)
	}
	changed = true
	if changed {
		fmt.Fprintln(out, " "+"bookkeeping updated: setup.json written (doctor is now fully available)")
	}
}

// menuStartup はメニュー「5) Startup / autostart」。現状表示→登録/除去の対話。
// 登録実行は ops.AutostartInstall/Uninstall と同一コア(2階建て。autostart_cmd と同じ)。
func menuStartup(paths setup.Paths, in *bufio.Reader, out io.Writer) error {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := ops.AutostartStatusInfo(paths)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "")
	fmt.Fprintf(out, "Startup / autostart (%s)\n", st.Kind)
	if st.Registered {
		fmt.Fprintf(out, "  registered: %s\n", st.Command)
	} else {
		fmt.Fprintln(out, "  registered: no (install writes `<runtime>/bin/gateway(.exe) serve` with the OS; dormant at login)")
	}
	if st.Legacy {
		fmt.Fprintln(out, "  note: legacy launcher-pointing registration found — reinstalling replaces it.")
	}
	if st.PathState != "" {
		fmt.Fprintf(out, "  user PATH : %s\n", st.PathDetail)
	}
	fmt.Fprintf(out, "  startup setting : %s\n", map[bool]string{true: "resident (dormant serve at login)", false: "manual"}[st.Startup == "resident"])

	action, ok := readLineDefault(in, out, "install / uninstall / status / (Enter=cancel): ", "")
	if !ok || strings.TrimSpace(action) == "" {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "install":
		usePath := false
		if runtime.GOOS == "windows" && askYes(in, out, "Also add the bin dir to your user PATH?", true) {
			usePath = true
		}
		res, err := ops.AutostartInstall(paths, ops.AutostartOptions{Path: usePath})
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "installed: %s (%s)\n", res.Kind, res.Target)
		for _, n := range res.Notes {
			fmt.Fprintln(out, "note: "+n)
		}
		log.Info("autostart install", "kind", res.Kind, "target", res.Target, "path", usePath)
		return nil
	case "uninstall":
		if !askYes(in, out, "Remove the autostart registration? (settings and keys are kept)", false) {
			return nil
		}
		res, err := ops.AutostartUninstall(paths, ops.AutostartOptions{})
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "removed: %s (%s)\n", res.Kind, res.Target)
		for _, n := range res.Notes {
			fmt.Fprintln(out, "note: "+n)
		}
		log.Info("autostart uninstall", "kind", res.Kind, "target", res.Target)
		return nil
	case "status":
		return nil // 表示済み
	default:
		fmt.Fprintln(out, "  (cancelled)")
		return nil
	}
}

// menuDoctor はメニュー「6) Diagnose」。隠しCLI doctor と同一コア(ops.Doctor)。
// CLIVersion はわからないため版差比較はせず(bin単体の版表示のみ)。
func menuDoctor(paths setup.Paths, out io.Writer) error {
	maxAge := int64(90)
	if v := os.Getenv("SECRETS_MAX_AGE_DAYS"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			maxAge = int64(n)
		}
	}
	_, err := ops.Doctor(ops.DoctorOptions{
		Dir:        paths.Dir,
		MaxAgeDays: maxAge,
		LoadSecrets: func() (*secrets.Secrets, error) {
			sec, _, err := secretsForPaths(paths)
			return sec, err
		},
		Stdout: out,
	})
	return err
}

func runtimeFromEnv() (setup.Paths, *secrets.Secrets, string, error) {
	dir, err := setup.ResolveDir("")
	if err != nil {
		return setup.Paths{}, nil, "", err
	}
	paths := setup.Layout(dir)
	data, err := os.ReadFile(paths.Identity)
	if err != nil {
		return paths, nil, "", fmt.Errorf("identityが読めません(%s): %w — `gateway` で再セットアップしてください", paths.Identity, err)
	}
	id, err := age.ParseX25519Identity(strings.TrimSpace(string(data)))
	if err != nil {
		return paths, nil, "", err
	}
	sec, err := secrets.Load(secrets.LoadOptions{EncryptedPath: paths.Secrets,
		Identity: strings.NewReader(id.String())})
	if err != nil {
		return paths, nil, "", fmt.Errorf("secretsの復号に失敗: %w", err)
	}
	recipients := sec.IdentityRecipients
	if len(recipients) == 0 {
		recipients = []string{id.Recipient().String()}
	}
	return paths, sec, id.Recipient().String(), nil
}

func menuAddModel(paths setup.Paths, in *bufio.Reader, out io.Writer) error {
	// [1/3] provider選択(既存保存キーの有無を見える化。保存済みならキー質問はスキップ)
	sec, recipients, err := secretsForPaths(paths)
	if err != nil {
		return err
	}
	prov, ok := pickProvider(in, out, sec, paths)
	if !ok {
		return ErrAborted
	}
	reusedKey := false
	var apiKey string
	if k := sec.APIKeys[prov.ID]; k != "" {
		apiKey = k
		reusedKey = true
	} else {
		// 新規プロバイダー(または設定済みでも未保存)のときのみキーを聞く(設計: 追加時のみ)
		spec, ok := askAPIKey(in, out, prov)
		if !ok {
			return ErrAborted
		}
		apiKey, err = ResolveAPIKeySource(spec, in)
		if err != nil {
			return err
		}
		verifyUpstream(prov, apiKey, out, false)
	}

	// [2/3] model(pi id = 実モデル名。エイリアス質問は廃止)
	// `skip` 入力=中断(何も変えずメニューへ戻る)。初回ウィザードでモデル登録を飛ばした
	// 環境が、キーだけ保存してモデルを後で決めるための出口でもある。
	// apiKey が解決済み(保存済み含む)なら上流カタログを提示する
	probeKey := apiKey
	if probeKey == "" {
		if k := sec.APIKeys[prov.ID]; k != "" {
			probeKey = k
		}
	}
	model, ok := askModel(in, out, prov, probeKey)
	if !ok {
		return ErrAborted
	}
	if model == "" {
		fmt.Fprintln(out, "  cancelled — nothing was changed. (The provider key is already stored; pick a model anytime.)")
		return ErrAborted
	}
	if err := validModelName(model); err != nil {
		return err
	}
	// 衝突確認: 同名モデルが別providerに割当済みなら移し替え確認(取り消し可)
	if owner, err := ops.FindModel(paths.Config, model); err == nil && owner != nil && owner.Provider != prov.ID {
		fmt.Fprintf(out, "\n  %q is currently assigned to provider %q (entry %q).\n", model, owner.Provider, owner.Key)
		if !askYes(in, out, fmt.Sprintf("  Re-assign it to %s?", prov.ID), false) {
			return ErrAborted
		}
	} else if owner != nil && owner.Provider == prov.ID {
		fmt.Fprintln(out, "  already registered on this provider — refreshing the entry.")
	}

	if err := ops.UpsertProvider(paths.Config, prov.ID, prov.BaseURL); err != nil {
		return err
	}
	if !reusedKey {
		if sec.APIKeys == nil {
			sec.APIKeys = map[string]string{}
		}
		sec.APIKeys[prov.ID] = apiKey
		if err := secrets.Save(paths.Secrets, sec, recipients); err != nil {
			return err
		}
	}
	isDefault := !hasDefaultModel(paths.Config)
	if err := ops.UpsertModel(paths.Config, prov.ID, model, isDefault); err != nil {
		return err
	}
	keyNote := "reused stored key"
	if !reusedKey {
		keyNote = "API key saved"
	}
	fmt.Fprintf(out, "added: %s → %s / %s (%s)%s\n", model, prov.ID, model, keyNote, defaultMark(isDefault))

	// [3/3] pi登録(既存登録済みなら提案。id=実モデル名のため /model に即出る)
	registered := piRegistered(paths)
	if registered && askYes(in, out, "[3/3] Register/refresh pi (models.json) now?", true) {
		if err := menuPiRegister(paths, out); err != nil {
			return err
		}
	} else if !registered {
		fmt.Fprintln(out, "  pi is not registered yet — use menu 4 when you want it.")
	}
	notifyReloadIfRunning(out, paths, menuPort(paths))
	return nil
}

// pickProvider はカタログからproviderを選ぶ。保存キーの有無をfpで見せる。
func pickProvider(in *bufio.Reader, out io.Writer, sec *secrets.Secrets, paths setup.Paths) (Provider, bool) {
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "[1/3] Choose a provider:")
	cfgProvs := map[string]bool{}
	for _, id := range currentProviders(paths) {
		cfgProvs[id] = true
	}
	idx := []Provider(nil)
	n := 0
	for _, p := range Catalog() {
		if p.Disabled {
			continue
		}
		n++
		mark := "     (new)"
		if cfgProvs[p.ID] {
			mark = "  existing"
		}
		if k := sec.APIKeys[p.ID]; k != "" {
			mark = fmt.Sprintf("  key stored (fp %s)", Fingerprint(k))
		}
		fmt.Fprintf(out, "  %d) %-12s %s%s\n", n, p.ID, p.Title, mark)
		idx = append(idx, p)
	}
	for {
		line := askLine(in, out, "Choose [1]", "1")
		if line == "" && len(idx) > 0 {
			return idx[0], true
		}
		if v, ok := pickNumber(line, len(idx)); ok {
			return idx[v-1], true
		}
		if id, ok := Look(line); ok && !id.Disabled {
			return id, true
		}
		fmt.Fprintf(out, "  choose 1-%d or a provider id (%s)\n", len(idx), strings.Join(EnabledIDs(), ", "))
	}
}

// piRegistered はpi側にgatewayブロックがあるか(既存models.jsonの有無)。
func piRegistered(paths setup.Paths) bool {
	data, err := os.ReadFile(piModelsPath())
	if err != nil {
		return false
	}
	return strings.Contains(string(data), "\"gateway\"")
}

// menuManageModels はメニュー3: 既定モデル変更とモデル削除。
func menuManageModels(paths setup.Paths, in *bufio.Reader, out io.Writer) error {
	rows, err := ops.ListAliases(paths.Config)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return errors.New("configにエイリアスがありません")
	}
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Registered models:")
	for i, r := range rows {
		mark := " "
		if r.Default {
			mark = "*"
		}
		entry := r.Alias
		if r.Alias != r.Model {
			entry = fmt.Sprintf("%s → %s", r.Alias, r.Model)
		}
		fmt.Fprintf(out, "  %d) %s %-28s %s\n", i+1, mark, entry, r.Provider)
	}
	fmt.Fprintln(out, "")
	opts := make([]string, len(rows))
	for i, r := range rows {
		opts[i] = r.Alias
	}
	s := askLine(in, out, fmt.Sprintf("Set default (1-%d, Enter=skip): ", len(rows)), "")
	if v, ok := pickNumber(s, len(rows)); ok {
		if err := ops.SetDefaultModel(paths.Config, opts[v-1]); err != nil {
			return err
		}
		fmt.Fprintf(out, "default model: %s\n", opts[v-1])
		notifyReloadIfRunning(out, paths, menuPort(paths))
	}
	s = askLine(in, out, fmt.Sprintf("Remove (1-%d, Enter=skip): ", len(rows)), "")
	if v, ok := pickNumber(s, len(rows)); ok {
		target := opts[v-1]
		if err := ops.DeleteAlias(paths.Config, target); err != nil {
			return err
		}
		fmt.Fprintf(out, "removed: %s\n", target)
		// 実モデル名キー(pi に載っていた)を消した場合はpi側の掃除を促す
		if !strings.Contains(target, "→") {
			fmt.Fprintln(out, "  note: run menu 4 (Register pi) to drop it from pi's /model.")
		}
		notifyReloadIfRunning(out, paths, menuPort(paths))
	}
	return nil
}

func menuReplaceKey(paths setup.Paths, in *bufio.Reader, out io.Writer) error {
	provs := currentProviders(paths)
	if len(provs) == 0 {
		return errors.New("configにプロバイダーがありません")
	}
	fmt.Fprintln(out, "")
	for i, p := range provs {
		fmt.Fprintf(out, "  %d) %s\n", i+1, p)
	}
	line, ok := readLineDefault(in, out, fmt.Sprintf("Which provider [1-%d]: ", len(provs)), "1")
	if !ok {
		return ErrAborted
	}
	n, okN := pickNumber(strings.TrimSpace(line), len(provs))
	if !okN {
		return fmt.Errorf("番号で選んでください: %v", provs)
	}
	target := provs[n-1]
	prov, exists := Look(target)
	if !exists {
		// 手動追加した未対応provider → 素の文字列で扱う
		prov = Provider{ID: target}
	}
	spec, ok := askAPIKey(in, out, prov)
	if !ok {
		return ErrAborted
	}
	key, err := ResolveAPIKeySource(spec, in)
	if err != nil {
		return err
	}
	sec, recipients, err := secretsForPaths(paths)
	if err != nil {
		return err
	}
	if sec.APIKeys == nil {
		sec.APIKeys = map[string]string{}
	}
	sec.APIKeys[target] = key
	if err := secrets.Save(paths.Secrets, sec, recipients); err != nil {
		return err
	}
	notifyReloadIfRunning(out, paths, menuPort(paths))
	fmt.Fprintf(out, "key replaced: %s (fp %s). No pi-side change needed.\n", target, fp(key))
	return nil
}

func menuPiRegister(paths setup.Paths, out io.Writer) error {
	sec, _, err := secretsForPaths(paths)
	if err != nil {
		return err
	}
	aliases, err := aliasesForPi(paths.Config, "")
	if err != nil {
		return err
	}
	port := menuPort(paths)
	gwKeys := sec.AllGatewayKeys()
	res, err := ops.PiInstall(ops.PiInstallOptions{
		ModelsPath: piModelsPath(),
		BaseURL:    fmt.Sprintf("http://127.0.0.1:%s/v1", port),
		Aliases:    aliases,
		GatewayKey: firstOr(gwKeys, ""),
		HasGatewayKey: func(k string) bool {
			for _, kk := range gwKeys {
				if kk == k {
					return true
				}
			}
			return false
		},
		// GatewayKeyが無い場合のfallback: ここで生成してsecrets保存まで行う
		NewGatewayKey: func() (string, error) {
			k, err := GenerateGatewayKey()
			if err != nil {
				return "", err
			}
			sec.GatewayKeys = appendUnique(sec.GatewayKeys, k)
			if r := sec.IdentityRecipients; len(r) > 0 {
				if err := secrets.Save(paths.Secrets, sec, r); err != nil {
					return "", err
				}
			}
			return k, nil
		},
	})
	if err != nil {
		return err
	}
	keep := "kept existing key"
	if !res.ReusedKey {
		keep = "generated a new key (also added to secrets)"
	}
	if res.BackupPath != "" {
		fmt.Fprintf(out, "backup: %s\n", res.BackupPath)
	}
	fmt.Fprintf(out, "pi models.json updated: %d alias models, gateway key %s.\n", res.ModelsCount, keep)
	fmt.Fprintln(out, "If pi was already open, restart pi (or run /reload in pi where available).")
	return nil
}

// secretsForPaths はメニュー系の共通ローダ(identity file 由来)。
func secretsForPaths(paths setup.Paths) (*secrets.Secrets, []string, error) {
	_, sec, recipient, err := runtimeFromEnv()
	if err != nil {
		return nil, nil, err
	}
	recs := sec.IdentityRecipients
	if len(recs) == 0 {
		recs = []string{recipient}
	}
	return sec, recs, nil
}

func notifyReloadIfRunning(out io.Writer, paths setup.Paths, port string) {
	if !httpAlive(port) {
		fmt.Fprintln(out, "note: gateway is not running; the change applies on next start.")
		return
	}
	sec, err := loadSecretsQuiet(paths)
	if err != nil {
		fmt.Fprintf(out, "note: could not notify reload (%v). Restart the gateway to apply.\n", err)
		return
	}
	keys := sec.AllGatewayKeys()
	if len(keys) == 0 {
		return
	}
	if err := NotifyReload("", keys[0]); err != nil {
		fmt.Fprintf(out, "note: reload通知に失敗したため、再起動で反映されます (%v)\n", err)
		return
	}
	fmt.Fprintln(out, "change notified to the running gateway (reload).")
}

func currentProviders(paths setup.Paths) []string {
	provs, err := configProviders(paths.Config)
	if err != nil {
		return nil
	}
	return provs
}

// currentSummary はメニュー上部に表示する現在状態(軽量・非秘匿)。
type menuState struct {
	Empty        bool
	Dir          string
	Providers    string
	DefaultModel string
	Running      string
}

func currentSummary(paths setup.Paths) menuState {
	st := menuState{Dir: paths.Dir}
	if _, err := os.Stat(paths.Config); err != nil {
		st.Empty = true
		return st
	}
	st.Providers = strings.Join(currentProviders(paths), ",")
	if f, err := readYAMLAliases(paths.Config); err == nil {
		st.DefaultModel = f.DefaultModel
	}
	if httpAlive(menuPort(paths)) {
		st.Running = "yes"
	} else {
		st.Running = "no (`gateway up` で起動)"
	}
	return st
}

// MenuPort はメニューが使うポート解決(env PORT > setup.json > 8080)のエクスポート版。
func MenuPort(paths setup.Paths) string { return menuPort(paths) }

func menuPort(paths setup.Paths) string {
	if v := os.Getenv("PORT"); v != "" {
		return v
	}
	if st, err := setup.LoadState(paths); err == nil && st != nil && st.Port != 0 {
		return fmt.Sprint(st.Port)
	}
	return "8080"
}

// httpAlive は /healthz への軽い生存確認(認証不要)。
func httpAlive(port string) bool {
	client := &http.Client{Timeout: 500 * time.Millisecond}
	resp, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func firstOr(list []string, def string) string {
	if len(list) > 0 {
		return list[0]
	}
	return def
}

func defaultMark(isDefault bool) string {
	if isDefault {
		return " (default)"
	}
	return ""
}

func loadSecretsQuiet(paths setup.Paths) (*secrets.Secrets, error) {
	sec, _, err := secretsForPaths(paths)
	return sec, err
}
