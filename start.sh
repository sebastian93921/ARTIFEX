#!/bin/sh
# ARTIFEX supervisor: exit 0 stops, 75 restarts immediately, other codes back off.
# Forward termination signals and wait for the child to finish graceful shutdown.
# Download verification and atomic replacement are handled by selfupdate.Bootstrap.
set -u
LANG_SEL="${ARTIFEX_LANGUAGE:-${ARTIFEX_LANGUAGE:-en}}"
case "$LANG_SEL" in ko|ko_*|ko-*|KO) LANG_SEL=ko ;; *) LANG_SEL=en ;; esac
msg(){ if [ "$LANG_SEL" = ko ]; then printf '%s' "$2"; else printf '%s' "$1"; fi; }


cd "$(dirname "$0")" || exit 1

BIN=./artifex
[ -x "$BIN" ] || { echo "[ARTIFEX] $(msg "Executable not found: $BIN" "실행 파일을 찾을 수 없습니다: $BIN")" >&2; exit 1; }

RESTART_CODE=75
MAX_DELAY=60

child=0
stopping=0
mcp_pid=0

# --- remote MCP runtime (loopback only) ---
# The Go server owns /mcp and proxies to this process, so no extra port is
# published. Dependencies are installed by the image (or `npm ci` in
# adapters/agent for a source/ZIP install); without them /mcp reports 503.
MCP_PORT="${ARTIFEX_MCP_PORT:-8790}"
app_port() {
	addr=":8787"
	prev=""
	for arg in "$@"; do
		case "$arg" in
			-addr=*) addr="${arg#-addr=}" ;;
			-*) ;;
			*) [ "$prev" = "-addr" ] && addr="$arg" ;;
		esac
		prev="$arg"
	done
	printf '%s' "${addr##*:}"
}
start_mcp() {
	[ -f adapters/agent/src/bin.js ] || return 0
	if [ ! -d adapters/agent/node_modules/@modelcontextprotocol/sdk ]; then
		echo "[ARTIFEX] $(msg "MCP runtime dependencies missing; /mcp is disabled until npm ci runs in adapters/agent" "MCP 런타임 의존성이 없어 /mcp가 비활성화됩니다. adapters/agent에서 npm ci를 실행하세요")" >&2
		return 0
	fi
	ARTIFEX_MCP_ADDR="127.0.0.1:${MCP_PORT}" \
	ARTIFEX_URL="${ARTIFEX_MCP_BACKEND_URL:-http://127.0.0.1:$(app_port "$@")}" \
	ARTIFEX_LANGUAGE="$LANG_SEL" \
		node adapters/agent/src/bin.js &
	mcp_pid=$!
}
stop_mcp() {
	if [ "$mcp_pid" -ne 0 ]; then
		kill -TERM "$mcp_pid" 2>/dev/null || true
		wait "$mcp_pid" 2>/dev/null || true
		mcp_pid=0
	fi
}

# The gateway reads ARTIFEX_MCP_URL; keep both sides on the same loopback port.
ARTIFEX_MCP_URL="${ARTIFEX_MCP_URL:-http://127.0.0.1:${MCP_PORT}}"
export ARTIFEX_MCP_URL

forward() {
	stopping=1
	if [ "$child" -ne 0 ]; then
		kill -TERM "$child" 2>/dev/null || true
	fi
}
trap forward INT TERM
trap 'stop_mcp' EXIT

start_mcp "$@"

delay=1
while :; do
	"$BIN" "$@" &
	child=$!

	wait "$child"
	code=$?
	if [ "$code" -gt 128 ]; then
		wait "$child"
		code=$?
	fi
	child=0

	if [ "$stopping" -eq 1 ]; then
		echo "[ARTIFEX] $(msg "Stopped" "중지됨")"
		exit 0
	fi

	case "$code" in
		0)
			echo "[ARTIFEX] $(msg "Exited normally" "정상 종료")"
			exit 0
			;;
		"$RESTART_CODE")
			echo "[ARTIFEX] $(msg "Restart requested (applying update)…" "다시 시작 요청 (업데이트 적용 중)…")"
			delay=1
			;;
		*)
			echo "[ARTIFEX] $(msg "Exited with code $code; restarting in ${delay}s" "종료 코드 $code; ${delay}초 후 다시 시작")" >&2
			sleep "$delay"
			delay=$((delay * 2))
			[ "$delay" -gt "$MAX_DELAY" ] && delay=$MAX_DELAY
			;;
	esac
done
