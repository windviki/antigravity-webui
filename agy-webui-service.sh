#!/usr/bin/env bash
#
# antigravity-webui（agy WebUI）服务控制脚本
#
#   ./agy-webui-service.sh start          启动 WebUI（脱离调用方进程树）
#   ./agy-webui-service.sh stop           停止 proxy 及其拉起的 language_server
#   ./agy-webui-service.sh restart        重启
#   ./agy-webui-service.sh status         查看状态与健康检查
#   ./agy-webui-service.sh logs           跟踪日志（Ctrl-C 退出）
#   ./agy-webui-service.sh url            打印访问地址（.env 里配了 EXTERNAL_HOST 才有完整地址）
#   ./agy-webui-service.sh check          自检实际下发的 HTML/JS（升级官方 language_server 后建议跑）
#   ./agy-webui-service.sh sync           立即把 agy CLI 的会话镜像一遍（平时 proxy 每分钟自动做）
#   ./agy-webui-service.sh reseed-token   用 agy CLI 的登录凭据重新播种本 WebUI 的凭据
#
# 说明：
#   这里跑的是 Google 官方 language_server --standalone（Antigravity IDE 自带的
#   hub WebUI），由本仓库的 Go 代理转发。它有自己的数据目录 ~/.gemini/antigravity
#   （CLI 用的是 ~/.gemini/antigravity-cli），所以并不是 agy CLI 会话的前端。
#
#   CLI 会话镜像（CLI_CONVERSATIONS=1）：官方 WebUI 只在自己的数据目录里找会话
#   正文，CLI 的会话在那里一律是“数据不存在”，而且界面会把来自 CLI 的会话挡在
#   侧边栏之外。开启后 proxy 做三件事：把 CLI 的会话文件做一致性快照复制到
#   ~/.gemini/antigravity/conversations（只读 CLI 的目录，一分钟一轮）；给官方
#   bundle 打一个补丁让这些会话出现在侧边栏；在没人使用 WebUI 时重启
#   language_server，让已经打开过的会话重新读盘（它加载过一次就不再读盘），
#   页面随后会自动刷新。在 WebUI 里可以接着 CLI 的会话继续聊，但那些轮次只存在
#   WebUI 的副本里，CLI 看不到；续聊过的那一个副本从此不再跟随 CLI。
#
#   登录凭据：standalone 的 language_server 从 ~/.gemini/jetski-standalone-oauth-token
#   读凭据，格式与 CLI 的 ~/.gemini/antigravity-cli/antigravity-oauth-token 完全相同。
#   首次 start 时如果本 WebUI 还没有凭据文件，就从 CLI 那份复制一份过来（只读 CLI
#   的文件，不改它）；之后两边各自独立刷新、互不影响。两边都没有时照样启动，在
#   WebUI 里点 Continue with Google 登录即可（登录链接会写进 .runtime/oauth-url.txt）。
#
# 配置（同目录 .env，参考 .env.example，与上游 start.sh 共用一份；环境变量优先）：
#   PORT=3103                  本地监听端口
#   HOST=127.0.0.1             监听地址（只经反向代理访问时，回环即可）
#   BASE_PATH=/proxy/3103      浏览器访问时的路径前缀，必须与反向代理的转发路径一致
#   EXTERNAL_HOST=example.com  反向代理对外的域名，只用来打印访问地址
#   CLI_CONVERSATIONS=1        在 WebUI 里列出并打开 agy CLI 的会话（见上），0 关闭
#   CLI_SYNC_INTERVAL=60       镜像 CLI 会话的间隔（秒）
#   UI_LOCALE=zh-CN            WebUI 界面语言（IETF BCP 47，如 zh-CN）；留空则用官方默认

set -u

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR" || exit 1

# ---------- 配置（环境变量 > .env > 默认值） ----------
env_port="${PORT:-}"
env_host="${HOST:-}"
env_base="${BASE_PATH:-}"
env_ext="${EXTERNAL_HOST:-}"
env_cli="${CLI_CONVERSATIONS:-}"
env_sync="${CLI_SYNC_INTERVAL:-}"
env_locale="${UI_LOCALE:-}"
if [[ -f .env ]]; then
  while IFS='=' read -r k v; do
    case "$k" in
      PORT)               env_port="${env_port:-$v}" ;;
      HOST)               env_host="${env_host:-$v}" ;;
      BASE_PATH)          env_base="${env_base:-$v}" ;;
      EXTERNAL_HOST)      env_ext="${env_ext:-$v}" ;;
      CLI_CONVERSATIONS)  env_cli="${env_cli:-$v}" ;;
      CLI_SYNC_INTERVAL)  env_sync="${env_sync:-$v}" ;;
      UI_LOCALE)          env_locale="${env_locale:-$v}" ;;
    esac
  done < <(sed -E 's/^(export[[:space:]]+)?([A-Za-z_]+)=[[:space:]]*"?([^"]*)"?[[:space:]]*$/\2=\3/' .env)
fi
PORT="${env_port:-3103}"
HOST="${env_host:-127.0.0.1}"
BASE_PATH="${env_base%/}"
EXTERNAL_HOST="${env_ext%/}"
case "$PORT" in ''|*[!0-9]*) PORT=3103 ;; esac
case "$env_cli" in
  ''|1|true|yes|on|TRUE|YES|ON)   CLI_CONVERSATIONS=1 ;;
  *)                             CLI_CONVERSATIONS=0 ;;
esac
CLI_SYNC_INTERVAL="${env_sync:-60}"
case "$CLI_SYNC_INTERVAL" in ''|*[!0-9]*) CLI_SYNC_INTERVAL=60 ;; esac
UI_LOCALE="${env_locale:-}"

BIN="$SCRIPT_DIR/antigravity-webui"
LS="$SCRIPT_DIR/bin/language_server"
RUNTIME="$SCRIPT_DIR/.runtime"
PID_FILE="$RUNTIME/webui.pid"
LOG_FILE="$RUNTIME/webui.log"
LS_LOG="$RUNTIME/language_server.log"

# CLI 与本 WebUI 的凭据文件（见文件头说明）
CLI_TOKEN="$HOME/.gemini/antigravity-cli/antigravity-oauth-token"
WEBUI_TOKEN="$HOME/.gemini/jetski-standalone-oauth-token"
# CLI 会话镜像（见文件头说明）
CLI_CONVERSATIONS_DIR="$HOME/.gemini/antigravity-cli/conversations"
MIRROR_SCRIPT="$SCRIPT_DIR/scripts/mirror-cli-conversations.py"

info() { printf '[agy-webui-service] %s\n' "$*"; }
die()  { info "错误：$*"; exit 1; }

mkdir -p "$RUNTIME"

# 只匹配本仓库二进制启动的 proxy / language_server；agy CLI（~/.local/bin/agy）永远匹配不到
proxy_pids() { pgrep -f "^$BIN --port $PORT( |\$)" || true; }
ls_pids()    { pgrep -f "^$LS --standalone" || true; }

# 直接访问本代理时不带路径前缀（反向代理转发前已经把 /proxy/<port> 去掉了）。
# 配了 BASE_PATH 后页面资源都指向带前缀的路径，所以只能经反向代理访问，直接开
# http://127.0.0.1:$PORT/ 是加载不出资源的。
is_up() { curl -s -o /dev/null --max-time 2 "http://127.0.0.1:$PORT/"; }

access_url() {
  if [[ -n "$BASE_PATH" ]]; then
    if [[ -n "$EXTERNAL_HOST" ]]; then
      info "访问地址：https://$EXTERNAL_HOST$BASE_PATH/（经反向代理转发，不能直接开本机端口）"
    else
      info "访问路径：$BASE_PATH/（经反向代理转发；在 .env 里配置 EXTERNAL_HOST 可打印完整地址）"
    fi
  else
    info "访问地址：http://$HOST:$PORT/（未配置 BASE_PATH，按站点根路径访问）"
  fi
}

# 把 CLI 的凭据复制给本 WebUI（仅在目标不存在，或显式 reseed 时）
seed_token() {
  local force="${1:-}"
  if [[ "$force" != "force" && -e "$WEBUI_TOKEN" ]]; then return 0; fi
  if [[ ! -r "$CLI_TOKEN" ]]; then
    [[ "$force" == "force" ]] && die "读不到 agy CLI 的凭据：$CLI_TOKEN"
    info "未找到 agy CLI 的凭据（$CLI_TOKEN），也未找到本 WebUI 的凭据；请在 WebUI 里登录"
    return 0
  fi
  mkdir -p "$(dirname "$WEBUI_TOKEN")" 2>/dev/null || true
  if [[ "$force" == "force" && -e "$WEBUI_TOKEN" ]]; then
    cp -p "$WEBUI_TOKEN" "$WEBUI_TOKEN.bak-$(date +%Y%m%d-%H%M%S)"
  fi
  ( umask 077; cat "$CLI_TOKEN" > "$WEBUI_TOKEN.tmp" && mv -f "$WEBUI_TOKEN.tmp" "$WEBUI_TOKEN" ) \
    || die "写入 $WEBUI_TOKEN 失败"
  info "已从 agy CLI 复制登录凭据 → $WEBUI_TOKEN"
}

start() {
  if is_up; then
    info "WebUI 已在运行（端口 $PORT）"
  else
    if [[ ! -x "$LS" ]]; then
      die "缺少官方 language_server（$LS），先执行：NO_PROXY=storage.googleapis.com ./start.sh update"
    fi
    if [[ ! -x "$BIN" ]]; then
      command -v go >/dev/null 2>&1 || die "proxy 二进制缺失且 PATH 里没有 go：$BIN"
      info "编译 antigravity-webui…"
      (cd "$SCRIPT_DIR" && go build -o "$BIN" .) || die "go build 失败"
    elif [[ -n "$(find "$SCRIPT_DIR" -maxdepth 1 -name '*.go' -newer "$BIN" 2>/dev/null | head -1)" ]]; then
      if command -v go >/dev/null 2>&1; then
        info "源码有更新，重新编译 antigravity-webui…"
        (cd "$SCRIPT_DIR" && go build -o "$BIN" .) || die "go build 失败"
      else
        # 开机启动等精简环境里 PATH 上可能没有 go：现有二进制仍可用，不必拒绝启动
        info "提示：源码比二进制新，但 PATH 里没有 go，先沿用现有二进制（$BIN）"
      fi
    fi
    seed_token

    # CLI 会话镜像：没有 agy CLI、或现有二进制还不认识这个参数时，照常启动，只是不带它
    local args=("$BIN" --port "$PORT" --bind "$HOST")
    [[ -n "$BASE_PATH" ]] && args+=(--base-path "$BASE_PATH")
    [[ -n "$UI_LOCALE" ]] && args+=(--ui-locale "$UI_LOCALE")
    if [[ "$CLI_CONVERSATIONS" == 1 ]]; then
      if [[ ! -d "$CLI_CONVERSATIONS_DIR" ]]; then
        info "未找到 agy CLI 的会话目录（$CLI_CONVERSATIONS_DIR），不镜像 CLI 会话"
      elif ! "$BIN" --help 2>&1 | grep -q -- '--cli-conversations'; then
        info "提示：现有 proxy 二进制不认识 --cli-conversations，重新编译后才会镜像 CLI 会话"
      elif ! command -v python3 >/dev/null 2>&1; then
        info "提示：PATH 里没有 python3，镜像 CLI 会话需要它，这次不镜像"
      else
        args+=(--cli-conversations --cli-sync-interval "${CLI_SYNC_INTERVAL}s")
      fi
    fi
    info "启动 antigravity-webui（端口 $PORT，日志 $LOG_FILE）…"
    # setsid：自建会话/进程组，父 shell 或启动它的会话被清理时不受影响；nohup 再挡一次
    # SIGHUP。env -u NODE_OPTIONS：免得从 agent 会话（zcode / claude 等）里手工启动时，
    # 把会话注入的 node --require 钩子传给 WebUI 拉起的 node 子进程。
    env -u NODE_OPTIONS setsid nohup "${args[@]}" >>"$LOG_FILE" 2>&1 </dev/null &
    echo $! > "$PID_FILE"
    local i
    for i in $(seq 1 90); do
      is_up && break
      [[ -z "$(proxy_pids)" ]] && ! kill -0 "$(cat "$PID_FILE" 2>/dev/null)" 2>/dev/null && break
      sleep 1
    done
    is_up || { tail -n 15 "$LOG_FILE" 2>/dev/null; die "启动后 90 秒内未就绪，请查看 $LOG_FILE 与 $LS_LOG"; }
    # setsid 在自身已是进程组组长时会 fork 出真正的服务进程，$! 记录的可能是中间进程；
    # 就绪后用精确 pgrep 把真实 PID 回写，stop 时不会杀错。
    local real
    real="$(proxy_pids | head -1)"
    [[ -n "$real" ]] && echo "$real" > "$PID_FILE"
    info "就绪（proxy pid $(cat "$PID_FILE")，language_server $(ls_pids | tr '\n' ' ')）"
  fi
  access_url
}

stop() {
  info "停止 antigravity-webui…"
  local p
  for p in $(proxy_pids); do
    kill -TERM "$p" 2>/dev/null && info "已向 proxy 发送 SIGTERM（pid $p）"
  done
  # proxy 收到 SIGTERM 后会自己带掉 language_server；等它退完
  for _ in $(seq 1 30); do
    [[ -z "$(proxy_pids)" && -z "$(ls_pids)" ]] && break
    sleep 0.5
  done
  # 兜底：proxy 没走正常退出路径（被 SIGKILL、启动失败等）时，清掉它留下的 language_server
  for p in $(proxy_pids) $(ls_pids); do
    kill -KILL "$p" 2>/dev/null && info "已清理残留进程（pid $p）"
  done
  rm -f "$PID_FILE"
  info "已停止"
}

status() {
  local ver="未安装" pp lp
  [[ -f "$SCRIPT_DIR/bin/version.txt" ]] && ver="$(tr -d '[:space:]' < "$SCRIPT_DIR/bin/version.txt")"
  pp="$(proxy_pids | tr '\n' ' ')"
  lp="$(ls_pids | tr '\n' ' ')"
  printf 'proxy           : %s（端口 %s，路径前缀 %s）\n' "${pp:-未运行}" "$PORT" "${BASE_PATH:-无}"
  printf 'language_server : %s（官方 %s）\n' "${lp:-未运行}" "$ver"
  if is_up; then
    printf '健康检查        : OK\n'
  else
    printf '健康检查        : FAIL\n'
  fi
  if [[ -e "$WEBUI_TOKEN" ]]; then
    printf '登录凭据        : %s\n' "$WEBUI_TOKEN"
  else
    printf '登录凭据        : 无（下次 start 会尝试从 agy CLI 复制；或在 WebUI 里登录）\n'
  fi
  if [[ "$CLI_CONVERSATIONS" == 1 ]]; then
    printf 'CLI 会话镜像    : 开（最近一次： %s）\n' "$(grep '\[cli-mirror\]' "$LOG_FILE" 2>/dev/null | tail -1 | sed -E 's/^[0-9/]+ [0-9:]+ //')"
  else
    printf 'CLI 会话镜像    : 关\n'
  fi
  printf '界面语言        : %s\n' "${UI_LOCALE:-官方默认（跟随浏览器）}"
}

# 立即镜像一遍 agy CLI 的会话（proxy 运行时本来每分钟自动做一次；结果要等 hub
# 重启或页面自动刷新后才在已打开过的会话里出现）
sync_cli() {
  [[ -d "$CLI_CONVERSATIONS_DIR" ]] || die "未找到 agy CLI 的会话目录：$CLI_CONVERSATIONS_DIR"
  [[ -f "$MIRROR_SCRIPT" ]] || die "缺少 $MIRROR_SCRIPT"
  command -v python3 >/dev/null 2>&1 || die "PATH 里没有 python3"
  python3 -I "$MIRROR_SCRIPT" --source "$CLI_CONVERSATIONS_DIR" || die "镜像失败"
}

logs() { tail -n 50 -F "$LOG_FILE"; }

# 对实际下发的 HTML / main.js 做自检：路径前缀改写与 main.js 的两处基路径补丁是否生效、
# 注入的内联脚本语法是否正确。升级官方 language_server（./start.sh update）后建议跑一次；
# 官方 bundle 结构变了导致补丁打不上时，这里会报出来（proxy 日志里同时有 WARN）。
check() {
  is_up || die "服务未运行（端口 $PORT）"
  local html js bad=0
  html="$(curl -s --max-time 15 "http://127.0.0.1:$PORT/")"
  js="$(curl -s --max-time 120 "http://127.0.0.1:$PORT/main.js")"
  if [[ -z "$BASE_PATH" ]]; then
    info "未配置 BASE_PATH（按站点根路径访问），只检查注入脚本"
  else
    [[ "$html" == *'window.__AGY_BASE_PATH_RE__='* ]] && info "✓ HTML 已注入基路径定义" || { info "✗ HTML 缺少基路径定义"; bad=1; }
    [[ "$html" == *"src=\"$BASE_PATH/main.js\""* || "$html" == *"src=\"$BASE_PATH/main.js?"* ]] && info "✓ HTML 资源路径已加前缀" || { info "✗ HTML 资源路径未加前缀"; bad=1; }
    [[ "$js" == *'window.__AGY_BASE_PATH_RE__||'* ]] && info "✓ main.js 基路径钩子补丁生效" || { info "✗ main.js 未打上基路径钩子补丁：官方 bundle 变了，见 $LOG_FILE 里的 WARN"; bad=1; }
    [[ "$js" =~ window\.location\.origin\+\(typeof\ [A-Za-z0-9_\$]+===\"function\"\?[A-Za-z0-9_\$]+\(\)\|\|\"\":\"\"\) ]] \
      && info "✓ main.js RPC 基地址补丁生效" || { info "✗ main.js 未打上 RPC 基地址补丁：官方 bundle 变了，见 $LOG_FILE 里的 WARN"; bad=1; }
  fi
  if [[ -n "$UI_LOCALE" ]]; then
    [[ "$html" == *"\"locale\":\"$UI_LOCALE\""* ]] \
      && info "✓ language_server 已把界面语言设为 $UI_LOCALE" || { info "✗ HTML 的 __APP_CONFIG__ 里没有 locale=$UI_LOCALE"; bad=1; }
    [[ "$html" == *'data-agy-ui-i18n-shim'* ]] \
      && info "✓ 已注入 i18n 启动脚本（devMode + enable-i18n，不改应用包）" || { info "✗ HTML 缺少 i18n 启动脚本"; bad=1; }
  fi
  if [[ "$CLI_CONVERSATIONS" == 1 ]]; then
    [[ "$js" == *'CortexTrajectorySource.CLI||'* ]] \
      && info "✓ main.js 的 CLI 会话补丁生效" || { info "✗ main.js 未打上 CLI 会话补丁：官方 bundle 变了，见 $LOG_FILE 里的 WARN"; bad=1; }
    [[ "$html" == *'data-agy-cli-mirror-shim'* ]] \
      && info "✓ HTML 已注入 CLI 会话 shim" || { info "✗ HTML 缺少 CLI 会话 shim"; bad=1; }
  fi
  [[ "$html" == *'data-agy-base-path-shim'* && "$html" == *'data-agy-sidecar-iframe-shim'* ]] \
    && info "✓ 运行时 shim 已注入" || { info "✗ HTML 缺少运行时 shim"; bad=1; }
  if command -v node >/dev/null 2>&1; then
    printf '%s' "$html" | env -u NODE_OPTIONS node -e '
      let html = ""; process.stdin.on("data", d => html += d).on("end", () => {
        const re = /<script(?:\s[^>]*)?>([\s\S]*?)<\/script>/g; let m, n = 0, bad = 0;
        while ((m = re.exec(html))) { if (!m[1].trim()) continue; n++; try { new Function(m[1]); } catch (e) { bad++; console.error("  ✗ 内联脚本语法错误: " + String(e).slice(0, 140)); } }
        console.log(bad ? `✗ ${bad}/${n} 个内联脚本语法检查失败` : `✓ ${n} 个内联脚本语法检查通过`);
        process.exit(bad ? 1 : 0);
      });' || bad=1
  fi
  [[ $bad -eq 0 ]] || exit 1
  info "自检通过"
}

case "${1:-}" in
  start) start ;;
  stop) stop ;;
  restart) stop; start ;;
  status) status ;;
  logs) logs ;;
  url) access_url ;;
  check) check ;;
  reseed-token) seed_token force ;;
  sync) sync_cli ;;
  *) echo "用法: $0 {start|stop|restart|status|logs|url|check|sync|reseed-token}"; exit 1 ;;
esac
