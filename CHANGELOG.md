# Changelog

pi-llm-gateway の変更履歴。日付は JST、括弧内はコミットハッシュ。
形式は [Keep a Changelog](https://keepachangelog.com/ja/1.1.0/) に準拠。

## [Unreleased]

### セキュリティ修正 — 監査対応 第5段(M1: ドーマントCOLDでの認証前復号の解消)

- **COLDでもキー照合ができる仕組み**(監査M1の核): gatewayキーのSHA-256(検証器)を
  COLD時に保持し、**認証済みリクエストのみがwarm(復号)を起こす**順序に変更。
  - 供給源1: `setup.json` の新フィールド `gateway_key_hashes`(非秘匿。キー自体は書かない)。
    wizard(`gateway init`/`skip`)と `gateway keys add/remove` が自動で同期する
  - 供給源2: setup.jsonにハッシュが無い古い環境・手動構成では、初回warm後に
    Runtimeの鍵から検証器を獲得(平文は保持せず即ハッシュ化)。次回のCOLDから塞がる
  - 両方無い場合は従来動作(warm→認証)へフォールバックし、起動時に解消方法を警告
- **実害の解消**:
  - キー無し・誤キーのリクエストではwarm(復号)が**一切起きない**(401のみ)
    — ドーマントの存在意義が未認証リクエストで崩れる問題の解消
  - warm失敗時のクライアント応答を一般文の**503**(Retry-After付き)に統一し、
    identityファイルパスやシークレットマネージャのstderrを漏らさない(詳細はログのみ)
  - warm失敗後は**指数バックオフ**(1s→2s→4s→最大30s)で再試行を絞る。
    未認証相手がgateway経由で`AGE_IDENTITY_CMD`(外部シークレットマネージャ)を
    叩き続けられる増幅器としての機能を停止
- `auth.HashVerifier`: ハッシュ集合による定数時間照合(平文版と同一のタイミング均一化)。
  平文から構築(`NewHashVerifier`)とsetup.json由来のハッシュから構築
  (`NewHashVerifierFromHashes`)の2経路(誤って二重ハッシュしないための分離)
- 実機検証: キー無し/誤キー→401+warm無し、正キー→200+warm1回、keys add後の
  setup.jsonハッシュ同期、ハッシュ欠落環境のフォールバック警告 の全経路を確認
- テスト: 未認証でwarmしない(builds=0で担保)、正キーはwarmし検証器を維持、
  warm失敗でエラー詳細を漏らさない+バックオフ、フォールバックで初回warm後に獲得
- 全検証: `go test -race ./...` 成功、E2E 14/14、init E2E 63/63

### 修正 — 監査対応 第4段(Low: L1-L4・L7-L9、2026-12監査より / L5・L6は第2段で解消済み)

- **L1: 管理エンドポイントをlocalhost限定**(`cmd/gateway`): `/admin/reload` と
  `/admin/shutdown` はTCP接続元がループバック(127.0.0.1/::1)の場合のみ受け付ける。
  gatewayキーを持つLAN上のクライアントがサーバーを停止・再読込できない(403を返す)。
  gatewayはローカルサーバー前提のため、通常の`gateway down`/`keys -reload`運用に影響なし
- **L2: 認証失敗トラッカーの上限**(`internal/auth`): 追跡IP数を4096に上限化(超過時は
  最古の記録を追い出す)、512件ごとに期限切れIPを一括掃除。偽装IP総当たりでメモリ・CPUが
  無限に増加しない
- **L3: 上流とサーバーにタイムアウト導入**(`internal/providers` + `cmd/gateway`):
  上流はdial 10s/TLSハンドシェイク10s/応答ヘッダ30s/アイドル接続90s。サーバーは
  IdleTimeout 120s。**ReadTimeout/WriteTimeout/応答全体Timeoutは意図的に設定しない**
  (LLMの長時間streamを切断しないため。ボディはmaxBodyBytes、書込みはクライアント切断で保護)
- **L4: 32MiB超の非stream応答を502に**(`internal/providers`): これまでは静かに切り詰めて
  無効なJSONを200で返していた。切り詰めはエラーとし、OpenAI互換の502を返す
- **L7: バックアップの衝突耐性と型検査**(`internal/ops`): models.jsonのバックアップ名は
  ミリ秒解像度+衝突時のカウンタ接尾辞(同一秒の2回書き込みで元ファイルを失わない)。
  `providers` が配列等の非オブジェクトの場合、黙って `{}` に置換せずエラー(手動修復を促す)
- **L8: `secrets rotate --no-backup`**(`internal/ops` + `cmd/gateway`): identity漏洩が
  原因のローテーションでは、旧recipientで復号できる `.bak` の残置が目的に反するため作成
  しない(`--no-backup`)。既存 `.bak` の手動削除も案内。検証失敗時の自動復元は行わない旨を明示
- **L9: 情報露出の最小化とXMLエスケープ**(`internal/ops`): (a) doctor item6はBINDが
  ループバック外の場合、`/healthz` の無認証情報出しについてwarnを追加(案内: TLS/mTLS)。
  (b) WindowsタスクXMLのusernameをエスケープ(アカウント名に `&` `<` `>` を含めても壊れない)
- テスト: L1ガード(ループバック通過/非ループバック403)、L2上限、L4切り詰め→エラー、
  L7衝突耐性+非オブジェクト拒否、L9 XMLエスケープ+doctor警告 の回帰を追加
- 全検証: `go test -race ./...` 成功、E2E 14/14、init E2E 63/63

### 修正 — 監査対応 第2段(Runtime生存期間の作り直し、2026-12監査より / M2・M3・L5・L6)

- **参照カウント方式に再設計**(監査M2): `Runtime` に進行リクエストの参照数(`refs`)を持たせ、
  リクエストは(`Handlers.acquire`/`release`)でrefsを+1/-1しながら処理する。`SwapRuntime` は
  差し替え後、旧Runtimeのrefs==0を待ってから破棄する(上限timeout、streamの強制切断はしない)。
  warm確認→ZeroのTOCTOUと、Secretsの未同期書込みの両方をrefsで排除(`go test -race` が
  クリーン: 従来は4/4回失敗していた)
- **3秒のあきらめを廃止**(監査M2): Zeroの鍵消去はrefs==0まで待つ(LT streamの完了後も含む)。
  ハング時は上限後に諦めるがログに出し、次回Zero/停止で再試行される(ベストエフォート維持)
- **M3: `Adapter.Close`/`Registry.CloseAll` を新設**: 実APIキーのmemguardバッファ
  (`LockedBuffer.Destroy`)とアイドル接続(`CloseIdleConnections`)をRuntime破棄時に解放。
  warm/reloadのたびに鍵バッファが積増す問題の解消(mlock上限での将来panicの防止)。
  Closeは冪等(sync.Once)
- **L5: タイムアウトしたwarmの遅延完了を回収・破棄**: warmBudget超過でWarmを諦めても
  buildゴルーチンは動き続けるため、完成分を`pendingCh`で受け、次のWarm/Zero(Lock下)が
  破棄する(放置による鍵バッファリークの解消)
- **L6: reloadの片付け漏れを構造的に解消**: 差し替えと破棄は `SwapRuntime` 1箇所に集約
  (旧「Load→Swap→Zeroの分離」を解体。同時reloadでも漏れない)
- ストレステスト(`TestDormantGate_LifecycleStress`): Warm/Zero×60、reload×60、疑似chat
  ×4 goroutineを交差させ、(a)`-race`なし (b)破棄漏れ0(119/120は現行保持分で正常)
  (c)最終状態は健全なCOLD、の検証
- READMEのhanging stream時の挙動: Zeroは完了を待つが上限あり(30s)。実運用はLLMの
  stream timeoutに準ずる
- 全検証: `go test -race ./...` 成功、E2E 14/14、init E2E 63/63

### 修正 — 監査対応 第3段(M4 pi models.json権限 / M5 ストリーム途切、2026-12監査より)

- **M4: pi `models.json` とバックアップを0644固定で書かない**(`internal/ops`):
  既存ファイルの権限を引き継ぎ、新規作成は0600(gatewayキーを含むため)。`PiInstall`/`PiUninstall`
  と `.bak-*` 退避の両方を対象。**doctor item5bを新設**: models.json とバックアップを検査し、
  group/other 可読なら warn・書込可なら fail(`chmod 600 …` を提案)
- **M5: 上流ストリームの途切れを正常完了として扱わない**(`internal/providers` + `internal/handlers`):
  `ChatStream` のチャネル要素を `StreamEvent{Data, Err}` に変更。上流が接続切断・
  スキャン上限超過・**[DONE]無しの正常EOF**で終わった場合、閉じる前に Err≠nil を1つ流す。
  handlerはエラーイベントで `data: [DONE]` を**送らず**、OpenAI互換形のerrorイベント
  (`upstream_stream_interrupted`)を送り、ログに詳細(監査ログ: route=chat_completions_stream_error)
  を残す。コーディングエージェントが途切れた応答を完成とみなす問題の解消
- テスト: 上流切断(先頭chunk到達後にEOF)・[DONE]無しEOF・*[DONE]ありはエラーを出さない*の
  3経路(providers)と、handlerがエラーイベントで打ち切り[DONE]を送らないこと(handlers)
- 全検証: `go test -race ./...` 成功、E2E 14/14、init E2E 63/63

### 修正 — 監査対応 第1段(CI race+H1/H2、2026-12監査より)

- **CI に `go test -race ./...` を追加**(監査Step0): ドーマント周りのdata raceは
  `-race` 無しのCIでは検知できていなかった(M2が毎回再現していた)
- **H1: ドーマントCOLD時の SIGHUP/SIGTERM で panic して落ちる問題を修正**:
  `handlers.Load()`(nil安全なRuntime取得)を追加し、reload・停止後のZero・dormantGate.Zero
  を nil-safe に統一。COLD時のreloadは gate.mx 経由で直列化し「何もせず次のwarmで新config」
  とする(READMEのreload手順が常駐dormant環境でプロセスを撃っていた問題の解消)。
  同停止は rc=0 で正常終了(systemd に「失敗」と映らなくなる)
- **H2: 認証失敗レート制限が X-Real-IP 等の偽装ヘッダーですり抜ける問題を修正**:
  `chimw.RealIP` を廃止し、レート制限のclientIPはTCP接続元(RemoteAddr)のみを信用する。
  gatewayはプロキシ越し運用を前提としない(偽装での総当たり回避と他人IPでの締め出しの両方を塞ぐ)
- **Step0: 不安定テストの解消**: dormantGate.Zero のバックグラウンド処理完了を
  `waitZero()` で決定的に待てるようにし、`time.Sleep(50ms)` 依存のテストを置換
- **M2(最小対応)**: `Secrets.Zero()` のフィールド書換を `zeroLk`(mutex)で読み出し
  (`AllGatewayKeys`)と同期。`go test -race` が4回中4回失敗していた同レースを解消
  (参照カウント等の本格再構築は次段[Runtime再構築]で実施)
- E2E に回帰検証を追加: COLD時SIGHUPで待受継続、COLDでのSIGTERMはrc=0、
  偽装ヘッダー(X-Real-IP/X-Forwarded-For)でもレート制限は解除されない

### 追加 — セットアップでモデル登録をスキップする口(--skip-model / 設問[3/5]で `skip`)

- **モデルは後から決められる**: 初見ユーザーは「プロバイダーとキー」だけで通せ、モデル選択は
  上流カタログを確認してからにできる。キー/identity/config(空models)/ランチャ/setup.json/起動まで
  通常initと同一構成で用意し、modelsにはエントリを書かない
  - 対話ウィザード: 設問[3/5]で`skip`と入力(pi登録質問[4/5]は出ない。サマリに追加手順を表示)
  - 非対話: `gateway init --provider P --api-key SRC --skip-model --yes`(--model不使用)
  - メニュー1での追加時に `skip` で中断(キーだけ保存済みのまま終える。既存維持)
- **サーバーはモデル未登録のまま待ち受け可能**: configの`models`が空でも起動・待受・healthzは
  動作し(healthzの`models:{}`/`default_model:""`で可視)、認証済みリクエストは未知モデルの400と
  して扱われる(`config.LoadAllowEmpty`: 空/既定無しを許す新ローダ。providers整合は検査。`gateway
  serve`/reloadとも同一経路)。doctor item2 は「no models registered yet」を warn で出し追加口を提案
- `--print-json` はskip時も動作(`"model": ""`がスキップの機械可読サマリ)
- E2E `scripts/local-init-e2e.sh` に case 10(skip-model: 生成物/空models/待受)を追加


## [0.3.0] — 2026-11-18

### 変更 — autostart配線(C実装のwizard/メニュー接続: バッチ3 D残)

- **メニューに「5) Startup / autostart」を追加**: 現状表示(登録/PATH/startup設定)→install/uninstall/statusの対話実行。
  登録実行はC実装の `ops.AutostartInstall/Uninstall/StatusInfo` と同一コア(autostart_cmdと2階建て)。
  Windowsのみbin追加を `PATHにも追加するか` の1問(既定Yes=設計書)
- **対話ウィザードのresident選択が**autostart installを**その場で実行**(Options.AutoInstall):
  非対話(--yes/--startup resident)は setup.json焼き+`gateway autostart install`案内のみ=非対話E2E/CIへ
  OS書込みをさせない副作用分離
- doctor item7をC実装のAutostartStatusInfoへ統一(BのDetectAutostartは同関数内で共有)+PATH組込状态/startup表示
### 追加 — goreleaser配布 CI(バッチ3 F案)

- **`.goreleaser.yml` を新設**: 6ターゲット(builds: windows/amd64 **v2**+arm64、linux・darwin の amd64/arm64。
  memguard/x/sys は純Goのため CGO_ENABLED=0)のビルド+アーカイブ(windows=zip / それ以外=tar.gz)+
  checksums.txt+changelog(git log)。windowsのamd64だけv2(SSE4.2)、unix amd64はv1(古いCPU互換)で別buildに分離
- **バージョン焼き**: ldflags `-X main.appVersion={{ .Version }}`。ソース既定は `dev`(タグビルドでのみ確定。
  `gateway version`(-v)の出力書式はそのまま)
- **`.github/workflows/release.yml` を新設**: タグ `v*` push → goreleaser v2.20.2 でリリース
  (GitHub Release へasset添付。CI(ci.yml)とは独立)。初回リリースは手動タグ(README quickstartはリリース後反映)
- 検証: `goreleaser check` + `goreleaser release --snapshot --clean` をローカル実行(全6ターゲットの
  ビルド+アーカイブ生成+ldflags焼き込みを確認)

### 変更 — wizard/doctorの整合(バッチ3 D案: C依存を除く先行分)

- **wizard `[5/5]` 起動方式をresident推奨に改定**(設計 §6): `1)` login auto-start+dormant(既定)。
  resident選択は setup.jsonの`startup:"resident"` をそのまま焼く(B案のdormant serveが発現)。
  旧「later releaseへダウングレード」noteを廃止。**OS登録(autostart install)の自動実行はC案のコミットで配線**(次ステップ)
- **PrintSummary文言**(PR#1指摘): startup行は実際に走る登録コマンドライン(`…bin\gateway.exe serve`等)を示し、
  「your alias」語を廃止(pi id=実モデル名)、models.json再読込は「reopen /model」案内
- **ランチャ生成を新形式に**(design-batch3.md §1.2): up.cmd/up.sh は **env割当てを書かない**
  (serveがDiscoveryで解決)+ `start /b gateway.exe serve`+status確認(bashはdetach)。B案のfork廃止で旧形式は
  起動手段として壊れていたため(Bコミットの見落としを先送りせず修正)。旧形式の既存物はそのまま(1リリース互換)
- **doctor item7 を DetectAutostart(3OS) に統合**(旧autostartProbe[HKCU Runのみ]を撤去):
  登録済み=ok+コマンドライン表示、未登録=ok(manual運用)+「serve/autostart install」案内、
  **旧ランチャ参照(up.cmd等)の登録=warnで「再登録推奨」**。item6はhealthzの`dormant:true`を
  **dormant表示**(cold/dormant/warmを区別)

### 変更 — `up` の新仕様(バッチ3 B案: fork廃止・OS supervisor化)

- **`gateway up` はdetach spawnしない**(design-batch3.md §1.1/PR#1)。未稼働時:
  自動起動(serve直接登録)が **ある**→OS APIで発火(Windows=`schtasks /run`、Linux=`systemctl --user start`、
  macOS=`launchctl kickstart`)してREADY待ち(upReadyWait既定10s)。**無い**→ターミナルで
  `gateway serve`(フォアグラウンド)か `gateway autostart install`(常駐化)を案内してエラー終了。
  Windowsのjob kill-on-close問題(pi内からのupで子が道連れになる)と「8080迷子サーバー」を原理的に解消
- **internal/ops/autostart.go(新)**: serve直接登録の検出(DetectAutostart、読み取りのみ)+OS発火(AutostartFire)。
  WindowsはTask Schedulerタスク/L systemd unit/mL LaunchAgent。検出はE2E等からも副作用なしに呼べる
- `-log` フラグを非推奨化(serveのログ先は`<runtime>/gateway.log`。`up`はforkしない)。`spawn_windows.go`/
  `spawn_unix.go`への参照をup経路から撤去(ファイルはバッチ4で整理)
- E2E 6b: 未稼働up(未登録)は案内+rc=1、serve直接起動後のup=稼働確認rc=0を検証
### 追加 — autostart(バッチ3 C案): ログイン常駐のOS直接登録+--winhide+PATH組込

- **`gateway autostart install/uninstall/status`** を新設(メニュー5と同一コアの予備口。design-batch3.md §2)。
  登録内容はOS共通で **`<runtime>/bin/gateway(.exe) serve` の絶対パス1本のみ**(PORT/BIND/identityはserveが
  `setup.Discover`で自己解決)。install時に setup.json を `startup: "resident"` へ更新してドーマント有効化
  (§3)。旧ランチャ(up.cmd等)を参照する登録は検出して置換(旧値は削除し新登録を書く)
- OS別の登録実体: **Windows=Task Schedulerタスク `pi-gateway`**(schtasks /create /xml。LogonTrigger+
  `<RunLevel>LeastPrivilege</RunLevel>`+`ExecutionTimeLimit=PT0S`(72h自動停止の無効化)。HKCU Runでは
  `schtasks /run` でのOS発火が成立しないためTask Scheduler採用)、Linux=systemd --user unit(Type=simple+
  Restart=on-failure)、macOS=LaunchAgent plist(RunAtLoad+KeepAlive)。`up` からのOS発火(systemctl start /
  launchctl kickstart / schtasks /run)はB案コミット(先行済み)と接続
- `--print`(dry-run): 登録定義のみstdoutへ出力(OSへの副作用なし。E2E/CI用。E2Eにケース9追加)
- **`gateway serve --winhide`**: Windows専用新フラグ。起動直後に自コンソールを非表示化(GetConsoleWindow→
  ShowWindow(SW_HIDE))してTask Scheduler起動時のコンソール点滅を防ぐ(build tag分割: winhide_windows.go)
- **ユーザーPATH組込(Windows, --path)**: HKCU Environment Path へ `%USERPROFILE%\.pi-gateway\bin` を追加/
  除去。**setx不使用**(既存値のトランケート防止)。型保持(REG_EXPAND_SZ/REG_SZ)+重複skip(末尾差/大小文字差/
  %USERPROFILE%両形式)+書換え後 WM_SETTINGCHANGE 通知。unixでは `autostart status` にPATH組込状態を表示
- **serve --dormant / --no-dormant**: ドーマント起動の明示上書き(フラグ > env GATEWAY_DORMANT > setup.json
  startup)。設計書§3の注記(バッチ3 Cで実装)どおり serve_cmd.go で実装
- unit: 登録定義生成器(systemd/plist/schtasks XML)+PATH純粋計算+startup resident更新+CLI解析。実機での
  実登録(install/uninstall)の検収は配布先で実施(設計§7.3)

### 追加 — ドーマントモード(バッチ3 A案) + 詳細設計書

- **docs/design-batch3.mdを新設**: PR#1(docs/proposal-startup.md)のプロセス契約を正とするバッチ3の詳細設計
  (autostart 3OS仕様/up の新仕様/新ランチャ形式/dormant実装方針/PATH組込/goreleaser/検収要件)。
  以後のバッチ3実装は本書に従う
- **serveにドーマント状態機械を実装**(§8): setup.jsonの`startup=="resident"`(常駐構成)または
  `GATEWAY_DORMANT=1`で serveは**鍵を復号せずに待ち受け(COLD)**し `/healthz` は `dormant: bool` を新フィールド
  で返す(常時応答=warmトリガ外)。認証付き初回リクエストで**warm**(age復号+Runtime構築、singleflightで
  同時多発を集約、budget 10s=fail-closed)。**idle zero**: `IDLE_ZERO_MINUTES`(既定30。小数対応。0=無効)経過で
  COLDへ戻し in-flight完了後に `Secrets.Zero()`。passphrase保護identityは dormant不適合=通常ロードへ
  フォールバック(§8)。--winhideやautostart実装は後続コミット(設計書 B/C/D案)
- E2E: COLD起動でdormant:true→warm含むリクエスト200→idle経過でdormant回帰(dormant 3件追加)
- `IDLE_ZERO_MINUTES` のランチャ焼き込み廃止(PR#1): env明示/既定30分のみ

### 修正 — pi側models.jsonへの role 正規化(pi-aiのdeveloper送りを回避)

- pi-aiはreasoningモデルのsystemプロンプトを `developer` role で送るが、その判定はprovider名/baseURL依存。
  provider名"gateway"はpi-aiに未知のため reasoning:true のモデルが一律 developer で飛び、**Groq等が
  400 invalid role: developer** を返す(NVIDIA/ollamacloudは受理)。`pi install`/ウィザードが書く
  gatewayモデルに `"compat": {"supportsDeveloperRole": false}` を焼き system に統一(pi-aiの自動判定を
  上書き)。thinkingの挙動は変わらず、NVIDIA/groq/ollamacloudの各上流で共通に動作する。
  実機環境の反映はpi models.jsonのgateway再登録(`gateway pi install`相当/メニュー4)で差替え

docs/models.json公式schema: reasoning 既定はfalse; compatはprovider/model双方で指定可(pi.dev/schemas)。

### 変更 — runtime dir 自己解決（up.cmd/up.shの統合: PR#1 採用）

- **`gateway up/serve/down` が env無しで完結する**: envが無い場合は `GATEWAY_RUNTIME_DIR`(既定 `~/.pi-gateway`)
  の標準配置から CONFIG_FILE / SECRETS_FILE / AGE_IDENTITY_FILE を発見し、接続先/リッスンポートは
  PORT env > setup.json > ランチャ(`PORT=`/`BIND=`行の解析、doctorと同一規約) > 8080 の順で補う。
  env明示は常に優先(上級 identity env/CMD 経路・テストからの使い方は変わらない)。pi内・対話シェルから
  1コマンドで up/status/down が正しい runtime dir/ポートへ届くようになり、`8080誤判定→identity無しで
  serveが即死→10秒タイムアウト` の現象が解消(docs/proposal-startup.md PR#1: 全面採用。フォアグラウンド
  serve+OS supervisor化は第3バッチ・autostartの設計指針)。`up` 未指定時のログ先は `<runtime>/gateway.log`
  に変更(呼び出し元のカレントに散らばらない)。E2Eに「ランチャを経由せず env無しで up/status/down」を追加

### 修正 — 非対話init(--yes)でのキー流用経路が届かない配線漏れ

- `gateway init --provider P --model M --yes` で`--api-key`省略時の既存キー流用が、入口の必須チェック
  ("--provider と --api-key は非対話モードで必須")で拒否されていた(README/CHANGELOGと記述が矛盾)。
  入口は`--provider`のみ必須に緩和し、流用可否と未保存時のfail-closed(「API key が未指定」)はRunSetup側に委譲。
  `init_cmd_test.go` に流用成功+キー値保全・クリーン環境fail-closedの2テストを追加。usageも現行仕様に更新
  (`--yes`: --api-key optional if key stored、`--alias`: legacy表記)

### 変更 — モデル追加UXの再設計(pi id=実モデル名・キー再入力の廃止)

- **pi側のモデルidを実モデル名そのものに変更**(`/model` で `gpt-oss:120b [gateway]` のように出る):
  `pi install`/ウィザードはmodels.json のidにエントリの実モデル名を書き、config/models.yaml も
  実モデル名をエントリキーとして登録(`models.<実モデル名> → provider`)。旧エイリアスキー
  (`pi-glm`など、`--alias`や手編集)も gateway は完全一致で引き続き受理(互換維持・legacy表示をdoctorへ)
- **APIキーはプロバイダー追加時のみ**: 既存プロバイダーへのモデル追加では保存済みキーを流用し
  キー質問を出さない(メニュー1・非対話とも)。メニュー1のプロバイダー選択はキー保存状態(fp)を見せる。
  手入力キーの静かな上書き事故を廃止(キー保存は新規プロバイダー時/メニュー2の明示差し替え時のみ)
- **エイリアス質問の廃止**: ウィザード[3/5]とメニューのモデル追加は「実モデル名」1問のみ。
  `--alias` はlegacyオプションとして残置(piには表示されない旨を案内)
- **メニュー再構成**: 1) モデル追加(キー流用+pi登録をその場で提案) 2) APIキー差し替え
  3) 既定モデル変更/モデル削除(新設・ops.SetDefaultModel/DeleteAliasを配線) 4) pi再登録 6) 診断
- 非対話: `--api-key` 省略可(保存済みプロバイダーのみ)。`gateway init --provider ollamacloud
  --model gpt-oss:120b --yes` でキー不要
- 新規プロバイダー追加時のキー検証プローブをメニュー経路でも実施(初回ウィザードと同一)
- doctor: config重複実モデル検知(item2 warn)、pi id照合を実モデル名基準に更新+legacyエイリアス件数表示(item5)
- 移行: `gateway pi install`(メニュー4)再実行でpi models.jsonのidが新規約に差し替わる。
  pi内の既定モデルは旧idのままのため `/model` → 新id選択 → Ctrl+S で1回のみ再保存

### 追加 — doctor / models / secrets rotate(第2バッチ: 診断と保守のCLI化)

- `gateway doctor`: セットアップ環境の整合性診断10項目(design-distribution.md §10)。runtime dir/setup.json・
  models.yaml整合(alias→provider参照・既定モデル)・secrets復可+鍵齢(`SECRETS_MAX_AGE_DAYS`, 既定90日)・
  gatewayキー↔pi models.jsonapiKey 一致(定数時間比較)・pi alias乖離・稼働状態(`/healthz`; **coldは正常扱い**)・
  autostart(HKCU Run実体検査)・ポート競合/BIND(0.0.0.0警告)・runtime binaryとCLIの版差(アップデート忘れ検知)・
  Windows console codepage。出力は `[ok]/[warn]/[fail]/[skip]` 行+末尾fix提案、**exit code は fail>0 → 1,
  warn>0 → 0**。メニュー「6) Diagnose」と同一コア(`ops.Doctor`)
- setup.json無しのmanual構成(wizard移行前の環境)はランチャ(up.cmd/up.sh)から PORT/BIND を解析する
  フォールバックを追加 — 既存の常駐環境でもdoctorが正しいポートで診断できる
- `gateway models`: config/models.yaml 基準のエイリアス表表示(defaultに*印。piの`/model`と同じid列挙)
- `gateway secrets rotate`: scripts/rotate-secrets.sh のGo化(Windows対応)。recipient付け替え/鍵齢
  リフレッシュ。旧ファイルを `.bak` 退避+保存後に復号ラウンドトリップ検証、失敗時は旧ファイルへ復元
  (fail-closed)。`SECRETS_DECRYPT_CMD` 経路では recipient 必須。`--skip-verify` はidentity自体の
  ローテーション時のみ(bash版と同一契約)。メニュー「7) secretsローテーション」と同一コア(`ops.RotateSecrets`)
- `internal/ops` に `Doctor / RotateSecrets / ListAliases / PrintModelsTable` を追加
  (`golang.org/x/sys` を direct 依存に昇格: codepage/HKCU Run 検査用)

### 修正 — Guard が任意のCWDからの隠しコマンドを誤って拒否

- `setup.Guard()` は runtime dir が完全(config+secrets揃い=セットアップ済み扱い)でも、カレントに
  同じ構成があることを要求していたため、ランチャ(=runtime dir cd)以外の場所から `doctor` 等を実行すると
  「未セットアップ」で誤って拒否された。runtime dir 完全時は CWD 要件を外す(未セットアップ判定は維持)
- メニュー(2回目以降の裸`gateway`)入口で、setup.json 無しのmanual構成(wizard移行前の環境)を
  自動棚卸し: setup.json 生成(doctor [1])+ 実行中CLIをruntime binへ自己コピー(doctor [9] 版差の解消)。

### 修正 — ウィザードで選択可能な nvidia / groq / openrouter がサーバー起動時に必ず失敗する問題

- `cmd/gateway` のregistry構築 switch に `openrouter` / `groq` / `nvidia` の配線が漏れており、
  ウィザードで該当providerを選ぶとconfig生成は成功するが実際の起動は常に
  「未知のprovider \"nvidia\" がconfigにあります」で失敗していた(adapter自体は 2026-09-09 に実装済み)
- `providers.NewOpenRouter / NewGroq / NewNVIDIA` をbuildRuntimeに接続し、ウィザードcatalogと
  ランタイムの一貫性を検証するテスト(`TestBuildRuntimeRegistersAllCatalogProviders`)を追加:
  カタログの全enabled providerがregistryへ接続されること+未知providerは従来通りfail-closed の2段構え

### 追加 — gateway up / status / down(起動・状態・停止の1コマンド化)

- `gateway up`: 稼働確認(`/healthz`)→未稼働なら**バックグラウンド起動**(子プロセスをデタッチ、Windowsは DETACHED_PROCESS+HideWindow、Unixは Setsid)→READY表示。冪等なのでセッション先頭で何度実行しても安全
- `gateway status`: URL・uptime・pid・エイリアス→provider割当・鍵数を表示。未起動でもエラーにしない(pi連携向け)
- `gateway down`: `POST /admin/shutdown`(新エンドポイント、gatewayキー認証)で**安全停止**(稼働中リクエスト完了後に閉じる)。キー解決順: `-key` → env `GATEWAY_KEY` → secrets復号(先頭)
- サーバー側: `GET /healthz`(認証不要、非秘匿のみ: uptime/pid/default_model/models/providers/gateway_keys/recipients)を追加。authは経路グループ方式に再構成
- **ポート整合**: keys CLIの `-reload` 通知先と `up/status/down` 接続先は同一規則(`-addr` > env `GATEWAY_ADDR`(旧 `GATEWAY_RELOAD_ADDR`互換) > `http://127.0.0.1:<env PORT|8080>`)。サーバーとCLIの既定ポート不一致を解消
- 起動バナー: `READY: .../v1` + default_model + エイリアス概要(`aliasSummary`, 上限6で丸める) + ヒント
- `gateway version`(-v)とルート `-h` にコマンド一覧+例を表示
- keys opsに反映ヒント(`-reload` 未指定時)と `-quiet`(INFOログ非表示)を追加
- テスト: healthzハンドラ(JSON形状/ソート)・serviceフラグ解析・resolveGatewayURL(env順序)・up/up済み・down鍵送信・down未起動は非致命など

### 追加 — gateway keys 管理CLI(鍵の追加・削除・棚卸し)

- `gateway keys list`: 鍵の棚卸し。gatewayキー・provider上流キーの設定状況を、
  値そのものではなく指紋(先頭4文字 + SHA-256短縮)で表示
- `gateway keys add [VALUE]`: gatewayキーを追加。省略時はランダム生成
  (`gk-` + 128bit Base64URL)して一度だけ表示。重複追加は no-op
- `gateway keys remove VALUE`: gatewayキーを削除。完全一致 or ユニーク前方一致。
  最後の1本の削除はロックアウト防止のため拒否
- `gateway keys set PROVIDER [VALUE|-]`: `api_keys.<provider>` を設定。
  `-`/省略時は標準入力から1行(シェル履歴に鍵が残らない)
- `gateway keys unset PROVIDER`: `api_keys.<provider>` を削除
- 共通フラグ: `-reload`(保存後に `POST /admin/reload` を稼働中gatewayへ通知)、
  `-addr URL`(既定 `http://127.0.0.1:18080`、env `GATEWAY_RELOAD_ADDR`)、
  `-recipient age1...`(`SECRETS_DECRYPT_CMD` 使用時の再暗号化先、複数回指定可)
- フラグは位置引数の**前後どちら**でも可(標準flagパッケージの制限を回避する専用パーサ `extractKeyFlags`)
- 保存は `internal/secrets.Save`(新規): YAML再生成 → age再暗号化(armor) →
  0600一時ファイル → rename の原子的書き戻し。レガシー(version未指定)ファイルは version 1 に昇格
- 復号済みSecretsは処理後 `Zero()`(サーバーと同じ経路)、`memguard.Purge()` も併用
- 制限: `SECRETS_DECRYPT_CMD` は再暗号化用の公開鍵が得られないため、
  identity系env(AGE_IDENTITY_FILE 等)経由でない場合は `-recipient` が必須
- テスト: keys_cmd_test.go(追加/削除/ロックアウト/前方一致曖昧/stdin・set・unset/list の値非表示/
  -reload 失敗時の非致命/フラグ解析)、save_test.go(Save→Load ラウンドトリップ/原子的差し替え/version昇格)

### 変更

- `internal/secrets` の YAML タグに `omitempty` を導入(編集後の再保存時に空フィールドを出さない)

### 実機検証

- `/tmp/gwtest`(ollamacloud 実キー環境)で以下を確認:
  list表示、ランダム生成キーの追加→そのキーで `/v1/models` 200、
  `set Provider`(stdin)、`add -reload` で稼働中gatewayへの即反映
  (通知後すぐ新キーで200)、`remove <prefix> -reload`、`unset Provider`

## [0.1.0] — 2026-09-02 〜 2026-09-16

### 2026-09-16

- **テスト**: `internal/sse` / `internal/apierr` の単体テスト追加(両パッケージ カバレッジ100%)。
  マルチバイトChunk・nil flusher・エラー伝播・`[DONE]`終端・code any型透過・JSON特殊文字エスケープなどを検証 (ec7e694)
- **テスト**: `scripts/local-e2e.sh` を追加。ダミーキー経路8項目(起動401 / models 200 /
  未知モデル400 / admin reload / 上流401透過(非stream+stream) / 総当たり429)をローカル実行で自動検証。
  `OLLAMA_API_KEY` を渡すと実リクエスト検証(日本語往復 + SSEチャンクassert)も追加 (2f08e78)
- **運用開始**: 実キー(ollamacloud / gpt-oss:120b)でライブ運用開始。
  日本語往復・SSEストリーミングを確認。学習事項: モデル名はタグ必須(`gpt-oss:120b` 等)、
  gpt-oss は reasoning が `max_tokens` を消費する (手動検証 / README クイックスタート)

### 2026-09-09

- **鍵保護の本格強化**: ホットリロード(`SIGHUP` + `POST /admin/reload`、fail-safe・旧Secrets.Zero())、
  `gateway -check` モード(復可否/config/欠落キー/鍵齢/identity公開鍵を報告)、
  `SECRETS_MAX_AGE_DAYS`(既定90)による鍵齢警告、`STRICT_KEYS=1` で欠落キー時起動拒否、
  欠落キー診断の一括化。CI に shellcheck、README環境変数表の整合テスト (293c299)
- **プロバイダー追加**: openrouter / groq / nvidia(いずれもOpenAI互換APIで `NewOpenAICompat` 流用)。
  configエイリアス: `pi-openrouter` / `pi-groq` / `pi-nvidia` (2836dd3)
- **鍵保護5改修**(コスト順):
  - egress許可リスト(設定済み `base_url` ドメイン以外への上流接続拒否、リダイレクト経由もガード) `EGRESS_ALLOWLIST`
  - 認証失敗レート制限(IP別失敗カウンタ、`AUTH_MAX_FAILURES` 既定20、TTL減衰、超過で429+Retry-After)
  - 監査ログの改ざん耐性(internal/audit ハッシュチェーン、全エントリに `audit_id`)
  - memguard 導入(実APIキーを mlock・メモリ内暗号化・ガードページ付き LockedBuffer へ格納、終了時 Purge)
  - `SECRETS_DECRYPT_CMD`(復号を age CLI へ委譲、YubiKey 等 ageプラグイン鍵に対応; 6559379 でREADME整備)
  (eaf1854/6559379)
- **鍵保護の焦点強化**: `AGE_IDENTITY_CMD`(コマンド stdout を identity として取得。Vault/AWS/GCP非依存、
  出力はメモリ上のみ・ログ禁止)、identity ソースの複数指定は起動拒否、
  `rotate-secrets.sh` に復号ラウンドトリップ検証(fail-closed)・複数recipient・`.bak` 退避・identityローテーション手順 (c5e3cdb)

### 2026-09-02

- **プロジェクト立ち上げ**: GitHub リポジトリ(trork-code/pi-llm-gateway、Private)作成、
  Go スキャフォールド(README/仕様書/config例/secrets手順)を push (9a46595)
- **フル実装**: 全パッケージ(apierr/auth/config/secrets/providers/sse/handlers + cmd/gateway)を
  テスト付きで実装。OpenAI素通し + streaming + auth が動作。Anthropic は 501 スタブ (43625be)
- **ollamacloud プロバイダー追加**: Ollama Cloud はOpenAI互換APIのため `NewOpenAICompat` で流用。
  config例: `pi-ollama → gpt-oss:120b` (2180d19)
- **APIキー保護の多層防御**(仕様書§7.5 対応):
  - identity のパスフレーズ保護(`AGE_PASSPHRASE`, scrypt)対応
  - `AGE_IDENTITY` env(シークレットマネージャ注入)対応
  - 秘密鍵ファイルは owner-only 必須・`secrets.yaml.age` は world-writable 拒否(hardening)
  - 起動時の RLIMIT_CORE=0 + 監査ログ(モデル/成否/所要時間のみ・内容非表示) + 平文バッファwipe/Secrets.Zero()
  - `BIND` 既定を 127.0.0.1 に(既定はループバックのみ)
  - TLS / mTLS(`MTLS_CA=RequireAndVerifyClientCert`)
  - CI に gitleaks、`scripts/rotate-secrets.sh`
  - auth は複数 gateway_keys 対応(constant-time)
  (0bf507b)

### 既知の制限(0.1.0時点)

- Anthropic プロバイダーは 501 スタブ(実装はロードマップ)
- 鍵値編集を伴う自動ローテーションは、シークレットマネージャ(`AGE_IDENTITY_CMD`)側で管理する構成を推奨(`rotate-secrets.sh` は手動実行)
- レート制限は IP 単位で、陽性リクエストも同一 IP からはブロックされる(手動テストは正常系→総当たりの順で)