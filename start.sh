#!/usr/bin/env bash
set -euo pipefail

SOURCE="$(readlink -f "${BASH_SOURCE[0]}")"
DIR="$(cd "$(dirname "$SOURCE")" && pwd)"
cd "$DIR"

load_env_file() {
  local f="$1"
  [ -f "$f" ] || return 0
  while IFS= read -r line || [ -n "$line" ]; do
    line="${line%$'\r'}"
    case "$line" in
      ''|'#'*) continue ;;
    esac
    line="${line#export }"
    case "$line" in
      *=*)
        local k="${line%%=*}"
        local v="${line#*=}"
        k="$(printf '%s' "$k" | tr -d '[:space:]')"
        [[ "$k" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || continue
        if [[ "$v" =~ ^\"(.*)\"$ ]] || [[ "$v" =~ ^\'(.*)\'$ ]]; then
          v="${BASH_REMATCH[1]}"
        fi
        if [ -z "${!k+x}" ]; then
          export "$k=$v"
        fi
        ;;
    esac
  done < "$f"
}

load_env_file "$DIR/.env"
load_env_file "$DIR/.runtime/.env"

export PORT="${PORT:-3103}"
export HOST="${HOST:-0.0.0.0}"

format_listen_target() {
  case "$HOST" in
    tailscale|TAILSCALE)
      printf '127.0.0.1 + tailscale (port %s)' "$PORT"
      ;;
    *,*)
      printf '%s (port %s)' "$HOST" "$PORT"
      ;;
    *)
      printf 'http://%s:%s' "$HOST" "$PORT"
      ;;
  esac
}

RUNTIME_DIR="$DIR/.runtime"
PID_FILE="$RUNTIME_DIR/webui.pid"
LOG_FILE="$RUNTIME_DIR/webui.log"
BIN_PATH="$DIR/antigravity-webui"
LS_BIN="$DIR/bin/language_server"
VER_FILE="$DIR/bin/version.txt"

mkdir -p "$RUNTIME_DIR"

local_version() {
  if [ -x "$LS_BIN" ] && [ -f "$VER_FILE" ]; then
    tr -d '[:space:]' < "$VER_FILE"
  else
    printf 'not installed'
  fi
}

get_running_pid() {
  if [ -f "$PID_FILE" ]; then
    local pid
    pid="$(tr -d '[:space:]' < "$PID_FILE" 2>/dev/null || true)"
    if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
      if ps -p "$pid" -o args= 2>/dev/null | grep -q "antigravity-webui"; then
        printf '%s' "$pid"
        return 0
      fi
    fi
    rm -f "$PID_FILE"
  fi
  return 1
}

ensure_ready() {
  if [ ! -x "$LS_BIN" ]; then
    echo "[launcher] Official language_server not found. Downloading..."
    "$DIR/scripts/update-ls.sh"
  fi
  if [ ! -x "$BIN_PATH" ] || [ "$DIR/main.go" -nt "$BIN_PATH" ]; then
    echo "[launcher] Building proxy binary..."
    go build -o "$BIN_PATH" .
  fi
}

stop_background() {
  local pid
  if pid="$(get_running_pid)"; then
    echo "[launcher] Stopping background service (PID $pid)..."
    kill -TERM "$pid" 2>/dev/null || true
    for _ in $(seq 1 20); do
      if ! kill -0 "$pid" 2>/dev/null; then
        break
      fi
      sleep 0.25
    done
    if kill -0 "$pid" 2>/dev/null; then
      kill -KILL "$pid" 2>/dev/null || true
    fi
    rm -f "$PID_FILE"
    pkill -f "$DIR/bin/[l]anguage_server" 2>/dev/null || true
    echo "[launcher] Service stopped."
  else
    echo "[launcher] No background service is currently running."
  fi
}

start_foreground() {
  if get_running_pid >/dev/null 2>&1; then
    stop_background
  fi
  ensure_ready
  echo "[launcher] Starting Antigravity WebUI in foreground (Press Ctrl+C to stop)..."
  exec "$BIN_PATH" "$@"
}

start_background() {
  if get_running_pid >/dev/null 2>&1; then
    stop_background
  fi
  ensure_ready
  : > "$LOG_FILE"
  nohup "$BIN_PATH" "$@" >> "$LOG_FILE" 2>&1 </dev/null &
  local pid=$!
  printf '%s\n' "$pid" > "$PID_FILE"

  echo "[launcher] Starting Antigravity WebUI in background (PID $pid)..."
  for _ in $(seq 1 30); do
    if ! kill -0 "$pid" 2>/dev/null; then
      echo "[launcher] Failed to start. Recent logs:" >&2
      tail -n 20 "$LOG_FILE" >&2 || true
      rm -f "$PID_FILE"
      return 1
    fi
    local code
    code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 1 "http://127.0.0.1:${PORT}/" 2>/dev/null || true)"
    if [ "$code" = "200" ] || [ "$code" = "401" ]; then
      local listen_line
      listen_line="$(grep -m1 'Listening on ' "$LOG_FILE" 2>/dev/null | sed 's/.*Listening on //' || true)"
      echo "[launcher] Service is up!"
      echo "  Local URL : http://127.0.0.1:${PORT}"
      if [ -n "$listen_line" ]; then
        echo "  Listen    : ${listen_line}"
      else
        echo "  Bind Addr : $(format_listen_target)"
      fi
      echo "  PID       : ${pid}"
      echo "  Log File  : ${LOG_FILE}"
      echo "  Stop Cmd  : agy-web stop"
      return 0
    fi
    sleep 0.25
  done

  echo "[launcher] Process is running (PID $pid) but WebUI did not respond yet. Check logs: $LOG_FILE"
}

check_and_update_interactive() {
  echo ""
  local rc=0
  "$DIR/scripts/update-ls.sh" --check || rc=$?

  if [ "$rc" -eq 10 ]; then
    local ans=""
    read -r -p "Download and install the latest version now? [y/N]: " ans || ans=""
    case "$ans" in
      y|Y|yes|YES)
        local was_running="no"
        if get_running_pid >/dev/null 2>&1; then
          was_running="yes"
          stop_background
        fi
        "$DIR/scripts/update-ls.sh"
        if [ "$was_running" = "yes" ]; then
          local restart_ans=""
          read -r -p "Restart background service with the new version? [Y/n]: " restart_ans || restart_ans=""
          case "$restart_ans" in
            n|N|no|NO) ;;
            *) start_background ;;
          esac
        fi
        ;;
      *)
        echo "[launcher] Update skipped."
        ;;
    esac
  elif [ "$rc" -eq 0 ]; then
    local force_ans=""
    read -r -p "Force re-download anyway? [y/N]: " force_ans || force_ans=""
    case "$force_ans" in
      y|Y|yes|YES)
        local was_running="no"
        if get_running_pid >/dev/null 2>&1; then
          was_running="yes"
          stop_background
        fi
        "$DIR/scripts/update-ls.sh" --force
        if [ "$was_running" = "yes" ]; then
          start_background
        fi
        ;;
      *) ;;
    esac
  else
    echo "[launcher] Update check failed (exit code $rc)." >&2
  fi
}

start_submenu() {
  local running_pid=""
  if running_pid="$(get_running_pid)"; then
    echo ""
    echo "Service is already running in background (PID $running_pid)."
    echo "  1) Restart in foreground"
    echo "  2) Restart in background"
    echo "  3) Stop background service"
    echo "  4) Back"
    local sub=""
    read -r -p "Select mode [1-4]: " sub || sub=""
    case "$sub" in
      1) start_foreground ;;
      2) start_background ;;
      3) stop_background ;;
      4|"") return 0 ;;
      *) echo "[launcher] Invalid choice." ;;
    esac
    return 0
  fi

  echo ""
  echo "Select startup mode:"
  echo "  1) Foreground (attach logs to terminal, Ctrl+C to stop)"
  echo "  2) Background (run as daemon, logs -> .runtime/webui.log)"
  echo "  3) Back"
  local mode=""
  read -r -p "Select mode [1-3]: " mode || mode=""
  case "$mode" in
    1) start_foreground ;;
    2) start_background ;;
    3|"") return 0 ;;
    *) echo "[launcher] Invalid choice." ;;
  esac
}

show_status() {
  local ver
  ver="$(local_version)"
  echo "Antigravity WebUI Status"
  echo "  Local version : ${ver}"
  echo "  Target listen : $(format_listen_target)"
  local pid
  if pid="$(get_running_pid)"; then
    echo "  Service state : Running (PID ${pid})"
    echo "  Log file      : ${LOG_FILE}"
  else
    echo "  Service state : Stopped"
  fi
}

interactive_menu() {
  while true; do
    local ver state pid
    ver="$(local_version)"
    if pid="$(get_running_pid)"; then
      state="Running (PID ${pid})"
    else
      state="Stopped"
    fi

    echo ""
    echo "========================================"
    echo "  Antigravity WebUI Launcher"
    echo "========================================"
    echo "  Local version : ${ver}"
    echo "  Listen target : $(format_listen_target)"
    echo "  Service state : ${state}"
    echo "----------------------------------------"
    echo "  1) Start service (Foreground / Background)"
    echo "  2) Check for remote updates"
    echo "  3) Cancel / Exit"
    echo "----------------------------------------"

    local choice=""
    if ! read -r -p "Select an option [1-3]: " choice; then
      echo ""
      echo "Cancelled."
      exit 0
    fi

    case "$choice" in
      1) start_submenu ;;
      2) check_and_update_interactive ;;
      3|q|Q)
        echo "Cancelled."
        exit 0
        ;;
      *)
        echo "[launcher] Invalid option: '$choice'. Please enter 1, 2, or 3."
        ;;
    esac
  done
}

# Non-interactive subcommand shortcuts (optional)
if [ "$#" -gt 0 ]; then
  case "$1" in
    fg|foreground) shift; start_foreground "$@" ;;
    bg|background) shift; start_background "$@" ;;
    stop)          stop_background ;;
    status)        show_status ;;
    check)         "$DIR/scripts/update-ls.sh" --check ;;
    update)        shift; "$DIR/scripts/update-ls.sh" "$@" ;;
    -h|--help)
      echo "Usage: $(basename "$0") [fg|bg|stop|status|check|update]"
      echo "Run without arguments for the interactive launcher menu."
      exit 0
      ;;
    *)
      echo "[launcher] Unknown command: $1 (run with --help for usage)" >&2
      exit 2
      ;;
  esac
  exit 0
fi

interactive_menu
