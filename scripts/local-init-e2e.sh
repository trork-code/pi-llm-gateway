#!/bin/sh
# scripts/local-init-e2e.sh — 第1バッチ配布ウィザード(gateway init)の非対話検収テスト。
#
# 検証内容(design-distribution.md §9 第1バッチ・検収要件):
#   1. 非対話 init(--yes)が runtime dir 一式(config/secrets/identity/launcher/bin/setup.json)を作る
#   2. pi models.json への gateway プロバイダーマージ(gatewayキー gk- + baseUrl + エイリアス)
#   3. 再実行で gatewayキーが流用され、ブロックが重複しない(§4.3 キー保全)
#   4. pi uninstall / pi install(再マージ)
#   5. 生成物から `gateway serve`(隠し・旧裸動作)が立ち上がり、認証が効く
#      (401未認証 → 200正キー → down)
#   6. 稼働中への変更反映(admin/reload)
#   6b. 統合(runtime dir 自己解決): ランチャを経由せず env 無しで up/status/down が完結
#      (docs/proposal-startup.md PR#1 方向: バイナリが標準配置/setup.json/identity を発見する)
#   7. セットアップ済み環境で裸 gateway(非TTY)は案内のみ(menuは対話専用)
#   8. 未セットアップ環境の隠しコマンド導線③(up → ガード文言 + exit 2)
#
# 実行: bash scripts/local-init-e2e.sh   (go と curl が必要。実ネットワークに触れない)
set -eu
cd "$(dirname "$0")/.."

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
FAILS=0

log() { printf '%s\n' "$1"; }
fail() { printf 'FAIL: %s\n' "$1"; FAILS=$((FAILS + 1)); }
expect() { # expect DESC WANT GOT
  if [ "$3" = "$2" ]; then log "ok   $1"; else fail "$1 (want='$2' got='$3')"; fi
}
contains() { # contains DESC SUB FILE
  if grep -q "$2" "$3" 2>/dev/null; then log "ok   $1"; else fail "$1 ($3 に '$2' が無い)"; fi
}
lacks() {
  if grep -q "$2" "$3" 2>/dev/null; then fail "$1 ($3 に '$2' があるべきでない)"; else log "ok   $1"; fi
}

# テスト用HOME(pi models.json もここに向ける)
export HOME="$WORK/home"
export USERPROFILE="$WORK/home"   # Windows(git-bash): os.UserHomeDir は USERPROFILE
mkdir -p "$HOME"
export GATEWAY_PI_MODELS="$HOME/pi/agent/models.json"
export GATEWAY_RUNTIME_DIR="$HOME/.pi-gateway"
RT="$HOME/.pi-gateway"
export OLLAMA_API_KEY="dummy-not-a-real-key"   # 上流検証は401/ネット不通非致命で続行する

log "=== ビルド ==="
GO="${GO:-go}"
command -v "$GO" >/dev/null 2>&1 || { log "ERROR: go が見つかりません(GO=PATHを指定可)"; exit 1; }
command -v curl >/dev/null 2>&1 || { log "ERROR: curl が見つかりません"; exit 1; }
# Windowsでは生成物に .exe を付ける(up の spawn 子が os.Executable() で実行するため)。
BINOUT="$WORK/gateway"
case "$(uname)" in
  *MINGW*|*MSYS*|*CYGWIN*|*Windows*) BINOUT="$WORK/gateway.exe" ;;
esac
"$GO" build -o "$BINOUT" ./cmd/gateway

GW="$BINOUT"
# 動的ポート: 残留サーバー等との衝突を避ける(18100-18140の空きポート)
port=""
for p in $(seq 18100 18140); do
  if ! curl -s --max-time 1 -o /dev/null "http://127.0.0.1:$p/healthz" 2>/dev/null; then
    port=$p; break
  fi
done
[ -n "$port" ] || { log "ERROR: 空きポートが見つかりません(18100-18140)"; exit 1; }
log "test port: $port"
base="http://127.0.0.1:$port"

log "=== 1. 非対話 init ==="
"$GW" init --provider ollamacloud --api-key env:OLLAMA_API_KEY --model gpt-oss:120b \
  --alias pi-e2e --port "$port" --no-start --yes --print-json --quiet >"$WORK/init1.json"
expect "init --yes 成功" "0" "$?"
if [ -f "$RT/setup.json" ]; then log "ok   setup.json 生成"; else fail "setup.json が無い"; fi
if [ -f "$RT/config/models.yaml" ]; then log "ok   config 生成"; else fail "config が無い"; fi
if [ -f "$RT/secrets/identity.txt" ]; then log "ok   identity 生成"; else fail "identity が無い"; fi
if [ -f "$RT/secrets/secrets.yaml.age" ]; then log "ok   secrets 生成"; else fail "secrets が無い"; fi
if grep -q "dummy-not-a-real-key" "$RT/setup.json" "$RT/secrets"/* "$RT/gateway.log" 2>/dev/null; then
  fail "非秘匿ファイルに実キーが漏れている"
else
  log "ok   非秘匿ファイルに実キー無し"
fi
BIN="$RT/bin/gateway"
if [ "$(uname)" = "Windows_NT" ] || [ -f "$RT/bin/gateway.exe" ]; then BIN="$RT/bin/gateway.exe"; fi
if [ -f "$BIN" ]; then log "ok   bin自己コピー($BIN)"; else fail "bin自己コピー無し($BIN)"; fi
if [ -f "$RT/up.cmd" ] || [ -f "$RT/up.sh" ]; then log "ok   ランチャ生成"; else fail "ランチャ無し"; fi
LCH="$RT/up.cmd"
[ -f "$LCH" ] || LCH="$RT/up.sh"
contains "ランチャ新形式(serve直接)" "serve" "$LCH"
if grep -q "^set PORT=\|^PORT=" "$LCH" 2>/dev/null; then
  fail "ランチャにenv割当てが残っている(新形式に更新を)"
else
  log "ok   ランチャにenv割当て無し(新形式)"
fi
contains "setup.json: provider記録" '"providers"' "$RT/setup.json"
contains "setup.json: alias記録" '"pi-e2e"' "$RT/setup.json"

log "=== 2. pi models.json マージ ==="
key1="$(grep -o 'gk-[0-9a-f]*' "$GATEWAY_PI_MODELS" | head -1)"
if [ -n "$key1" ]; then log "ok   gatewayキー(gk-)生成"; else fail "gatewayキーが無い"; fi
contains "baseUrl: ポート反映" "http://127.0.0.1:$port/v1" "$GATEWAY_PI_MODELS"
contains "pi id=実モデル名(新規約)" '"gpt-oss:120b"' "$GATEWAY_PI_MODELS"
contains "compat: system統一(Groq等の400予防)" '"supportsDeveloperRole": false' "$GATEWAY_PI_MODELS"
contains "api形式" '"openai-completions"' "$GATEWAY_PI_MODELS"

log "=== 3. 再実行(キー保全) ==="
"$GW" init --provider ollamacloud --api-key env:OLLAMA_API_KEY --model gpt-oss:120b \
  --alias pi-e2e --port "$port" --no-start --yes --print-json --quiet >"$WORK/init2.json"
key2="$(grep -o 'gk-[0-9a-f]*' "$GATEWAY_PI_MODELS" | head -1)"
expect "gatewayキー流用" "$key1" "$key2"
expect "gatewayブロック1つ" "1" "$(grep -c '"gateway": {' "$GATEWAY_PI_MODELS" || true)"
baks="$(find "$(dirname "$GATEWAY_PI_MODELS")" -maxdepth 1 -name "$(basename "$GATEWAY_PI_MODELS").bak-*" 2>/dev/null | wc -l)"
if [ "$baks" -ge 1 ]; then log "ok   バックアップ保持($baks世代)"; else fail "再実行でバックアップが無い"; fi

log "=== 4. 生成物からサーバー起動(隠し serve) ==="
AGE_IDENTITY_FILE="$RT/secrets/identity.txt" CONFIG_FILE="$RT/config/models.yaml" \
  SECRETS_FILE="$RT/secrets/secrets.yaml.age" BIND=127.0.0.1 PORT="$port" \
  "$GW" serve >"$WORK/gw.log" 2>&1 &
GWPID=$!
trap 'rm -rf "$WORK"; kill $GWPID 2>/dev/null || true' EXIT

up="no"
for _ in $(seq 1 50); do
  sleep 0.2
  c="$(curl -s -o /dev/null -w '%{http_code}' --max-time 2 "$base/v1/models" 2>/dev/null || true)"
  [ "$c" = "401" ] && { up="yes"; break; }
done
expect "サーバー立ち上がり(未認証401)" "yes" "$up"
c200="$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 "$base/v1/models" -H "Authorization: Bearer $key1")"
expect "gwキーで200" "200" "$c200"
curl -s --max-time 3 "$base/v1/models" -H "Authorization: Bearer $key1" >"$WORK/models.json"
contains "エイリアス列挙(/v1/models)" '"pi-e2e"' "$WORK/models.json"

log "=== 5. pi uninstall / install(再マージ) ==="
if GATEWAY_KEY="$key1" "$GW" pi uninstall >/dev/null; then
  log "ok   pi uninstall"
else
  fail "pi uninstall 失敗"
fi
lacks "uninstall後gatewayブロック無し" '"gateway": {' "$GATEWAY_PI_MODELS"
if GATEWAY_KEY="$key1" "$GW" pi install >/dev/null; then
  log "ok   pi install(再マージ)"
else
  fail "pi install 失敗"
fi
expect "uninstall→installでキー不変" "$key1" "$(grep -o 'gk-[0-9a-f]*' "$GATEWAY_PI_MODELS" | head -1)"

log "=== 6. 稼働中への変更反映(メニュー系コアの-notify相当) ==="
POST_OK="$(curl -s -o /dev/null -w '%{http_code}' -X POST "$base/admin/reload" -H "Authorization: Bearer $key1")"
expect "admin/reload 200" "200" "$POST_OK"

kill $GWPID 2>/dev/null || true
wait $GWPID 2>/dev/null || true

log "=== 6b. 統合: ランチャを経由せず env 無しで gateway serve/up/status/down 直接 ==="
# PR #1(docs/proposal-startup.md)の中核: バイナリが runtime dir の標準配置と
# setup.json(port/bind)/identity を自己解決する。
# up の新仕様(バッチ3 B案/design-batch3.md §1.1): fork(spawn)をしない。未稼働+未登録=案内+rc=1。
CLEAR_ENV="env -u PORT -u BIND -u CONFIG_FILE -u SECRETS_FILE -u AGE_IDENTITY_FILE -u AGE_PASSPHRASE -u SECRETS_DECRYPT_CMD -u GATEWAY_ADDR -u GATEWAY_RELOAD_ADDR -u GATEWAY_KEY"
set +e
UP_OUT="$(GATEWAY_RUNTIME_DIR="$RT" $CLEAR_ENV "$GW" up 2>&1)"; up_rc=$?
set -e
printf '%s\n' "$UP_OUT" >"$WORK/up_direct.out"
expect "未稼働up(未登録)はforkせず案内でrc=1" "1" "$up_rc"
contains "up案内: serve直接手順" "gateway serve" "$WORK/up_direct.out"
contains "up案内: autostart install" "autostart install" "$WORK/up_direct.out"
lacks "up案内にspawnの痕跡が無い(8080/READY無し)" "READY" "$WORK/up_direct.out"

# serve直接(フォアグラウンドをバックグラウンド実行)→up=probe(稼働確認)、status/down完結
set +e
GATEWAY_RUNTIME_DIR="$RT" $CLEAR_ENV "$GW" serve >"$WORK/serve_direct.log" 2>&1 &
SPID=$!
set -e
READY="no"
for _ in $(seq 1 40); do
  sleep 0.2
  c="$(curl -s -o /dev/null -w '%{http_code}' --max-time 2 "$base/v1/models" 2>/dev/null || true)"
  [ "$c" = "401" ] && { READY="yes"; break; }
done
expect "serve直接(env無し)で401待受" "yes" "$READY"

set +e
UP_OUT="$(GATEWAY_RUNTIME_DIR="$RT" $CLEAR_ENV "$GW" up 2>&1)"; up_rc=$?
set -e
printf '%s\n' "$UP_OUT" >"$WORK/up_running.out"
expect "up(稼働中)はrc=0" "0" "$up_rc"
contains "up直接: 稼働中表示(READY無し)" "稼働中です" "$WORK/up_running.out"
if grep -q "http://127.0.0.1:$port" "$WORK/up_running.out" 2>/dev/null; then
  log "ok   up直接のURLがsetup.json由来"
else
  fail "up直接のURLがsetup.json由来(内容: $(cat "$WORK/up_running.out" 2>/dev/null | head -3))"
fi

set +e
ST_OUT="$(GATEWAY_RUNTIME_DIR="$RT" $CLEAR_ENV "$GW" status 2>&1)"; st_rc=$?
set -e
printf '%s\n' "$ST_OUT" >"$WORK/status_direct.out"
expect "status 直接(env無し) rc=0" "0" "$st_rc"
contains "status直接: 稼働ポート表示" "$port" "$WORK/status_direct.out"

set +e
DN_OUT="$(GATEWAY_RUNTIME_DIR="$RT" $CLEAR_ENV "$GW" down 2>&1)"; dn_rc=$?
set -e
printf '%s\n' "$DN_OUT" >"$WORK/down_direct.out"
expect "down 直接(env無し) rc=0" "0" "$dn_rc"
contains "down直接: 受付表示" "停止を受け付けました" "$WORK/down_direct.out"
# shutdownは応答後に300ms待って閉じる。落ちるまで最長60s待つ(「000」含む判定)
off="no"
for _ in $(seq 1 300); do
  sleep 0.2
  c="$(curl -s -o /dev/null -w '%{http_code}' --max-time 2 "$base/healthz" 2>/dev/null || true)"
  if [ -z "$c" ] || [ "$c" = "000" ]; then off="yes"; break; fi
done
expect "down後 /healthz 到達不可" "yes" "$off"
# 念のためserve直接のプロセスを片付ける(downで落ちている場合は何もしない)
kill "$SPID" 2>/dev/null || true
if [ "$off" != "yes" ]; then
  log "[診断] healthz応答: $c / $port のLISTEN状況:"
  netstat -ano 2>/dev/null | grep ":$port" | head -5 || true
  tasklist 2>/dev/null | grep -i gateway || true
fi

log "=== 7. セットアップ済みで裸 gateway(非TTY)は案内のみ ==="
OUT="$(echo | "$GW" 2>&1)" || true
case "$OUT" in
  *"already set up"*) log "ok   案内表示(menuはTTY専用)" ;;
  *) fail "裸gatewayの済み案内が無い: $OUT" ;;
esac

log "=== 8. 未セットアップ環境の隠しコマンド導線③ ==="
unset GATEWAY_RUNTIME_DIR GATEWAY_PI_MODELS
export HOME="$WORK/home2"; export USERPROFILE="$WORK/home2"
mkdir -p "$HOME"
set +e
OUT="$(echo | "$GW" up 2>&1)"; rc=$?
set -e
case "$OUT" in
  *"not set up"*) log "ok   ガード文言表示" ;;
  *) fail "ガード文言が無い: $OUT" ;;
esac
expect "ガードは非ゼロ終了" "2" "$rc"

log "=== 9. autostart(dry-run登録定義/status/ガード) ==="
# (a) 未セットアップ環境ではautostartもガードされる(case 8 の続き。GATEWAY_RUNTIME_DIRは未設定)
set +e
ASOUT="$(echo | "$GW" autostart install 2>&1)"; asrc=$?
set -e
case "$ASOUT" in
  *"not set up"*) log "ok   autostart も隠し口のガード対象" ;;
  *) fail "autostartのガード文言が無い: $ASOUT" ;;
esac
expect "autostartのガードは非ゼロ終了" "2" "$asrc"

# (b) 環境を復元して --print(dry-run: OSへの副作用なしで登録定義を表示)
export HOME="$WORK/home"; export USERPROFILE="$WORK/home"
export GATEWAY_RUNTIME_DIR="$RT"
if "$GW" autostart install --print >"$WORK/autostart.xml" 2>"$WORK/autostart.err"; then
  log "ok   autostart install --print 成功"
else
  fail "autostart install --print が失敗"
fi
contains "登録定義: serve直接実行" "serve" "$WORK/autostart.xml"
case "$(uname)" in
  *MINGW*|*MSYS*|*CYGWIN*|*Windows*)
    contains "登録定義: gateway.exeを参照" "gateway.exe" "$WORK/autostart.xml"
    contains "登録定義: --winhide(Windows, コンソール非表示)" "winhide" "$WORK/autostart.xml"
    contains "登録定義: ログオントリガー" "<LogonTrigger>" "$WORK/autostart.xml"
    ;;
  *)
    contains "登録定義: binのgatewayを参照" "bin/gateway" "$WORK/autostart.xml"
    contains "登録定義: Restart=on-failure(systemd)" "Restart=on-failure" "$WORK/autostart.xml"
    ;;
esac
lacks "登録定義: up.cmd等のランチャ非参照" "up.cmd" "$WORK/autostart.xml"
lacks "登録定義: env割当て焼き込み無し" "PORT=" "$WORK/autostart.xml"
lacks "登録定義: 秘匿値焼き込み無し" "dummy-not-a-real-key" "$WORK/autostart.xml"
contains "登録定義のtarget: 登録名" "pi-gateway" "$WORK/autostart.err"

# (c) status: 未登録でも正常終了しtokenを出す(E2E環境では未登録)
if "$GW" autostart status >"$WORK/astatus.txt" 2>&1; then
  log "ok   autostart status 成功"
else
  fail "autostart status が失敗"
fi
contains "status: state token(未登録/登録済みどちらも可: 実機は登録済みの可能性もある)" "registered" "$WORK/astatus.txt"

log "=== 10. skip-model(モデル登録をスキップしたセットアップ) ==="
SKIP_RT="$WORK/home-skip/.pi-gateway"
mkdir -p "$WORK/home-skip"
if "$GW" init --provider ollamacloud --api-key env:OLLAMA_API_KEY --skip-model --yes \
    --runtime-dir "$SKIP_RT" --port "$port" --no-start >"$WORK/skip.out" 2>"$WORK/skip.err"; then
  log "ok   init --skip-model --yes 成功"
else
  fail "init --skip-model --yes 失敗"
fi
contains "skip: モデル未登録案内" "no model registered" "$WORK/skip.out"
lacks "skip: configにモデルが無い" "gpt-oss" "$SKIP_RT/config/models.yaml"
contains "skip: providerセクションは生成" "ollamacloud" "$SKIP_RT/config/models.yaml"
contains "skip: setup.json生成" "providers" "$SKIP_RT/setup.json"
# サマリJSON: model が空(--print-json)
if "$GW" init --provider ollamacloud --api-key env:OLLAMA_API_KEY --skip-model --yes \
    --runtime-dir "$SKIP_RT" --port "$port" --no-start --quiet --print-json 2>/dev/null |
    grep -q '"model": ""'; then
  log "ok   skip: print-jsonのmodelが空"
else
  fail "print-jsonのmodelが空でない"
fi
# 生成物から serve 起動 → モデル無しでも待ち受けが成立(healthzはdefault_model=""を返す)
CONFIG_FILE="$SKIP_RT/config/models.yaml" SECRETS_FILE="$SKIP_RT/secrets/secrets.yaml.age" \
  AGE_IDENTITY_FILE="$SKIP_RT/secrets/identity.txt" PORT="$port" \
  "$SKIP_RT/bin/gateway" serve >"$WORK/skip-serve.log" 2>&1 &
SERVE_PID=$!
ok_up=""
for _i in 1 2 3 4 5 6 7 8 9 10; do
  if curl -s --max-time 1 "$base/healthz" 2>/dev/null | grep -q '"models": {}'; then ok_up=1; break; fi
  sleep 0.5
done
if [ -n "$ok_up" ]; then log "ok   skip: モデル未登録でもserveが待ち受け(models: {})"; else fail "skip: serveが起動しない"; fi
kill "$SERVE_PID" 2>/dev/null || true
wait "$SERVE_PID" 2>/dev/null || true

printf '\n'
if [ "$FAILS" -eq 0 ]; then
  log "ALL PASS — init非対話フロー検収OK"
  exit 0
fi
log "FAILED: $FAILS 件"
exit 1