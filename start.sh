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
# Per-boot loopback secret: the app proves every proxied /mcp request came through
# it, so a local process cannot drive the sidecar directly. An unwritable file
# leaves the handshake disabled rather than breaking /mcp.
if [ -z "${ARTIFEX_MCP_LOCAL_SECRET_FILE:-}" ]; then
	ARTIFEX_MCP_LOCAL_SECRET_FILE="${TMPDIR:-/tmp}/artifex-mcp-$(id -u)-$$.secret"
fi
if [ ! -s "$ARTIFEX_MCP_LOCAL_SECRET_FILE" ]; then
	if command -v openssl >/dev/null 2>&1; then
		openssl rand -hex 32 >"$ARTIFEX_MCP_LOCAL_SECRET_FILE" 2>/dev/null || true
	else
		od -An -tx1 /dev/urandom 2>/dev/null | tr -d ' \n' | cut -c1-64 >"$ARTIFEX_MCP_LOCAL_SECRET_FILE" || true
	fi
	chmod 600 "$ARTIFEX_MCP_LOCAL_SECRET_FILE" 2>/dev/null || true
fi
export ARTIFEX_MCP_LOCAL_SECRET_FILE
app_port() {
	addr=":8787"
	prev=""
	for arg in "$@"; do
		case "$arg" in
			-addr=*|--addr=*) addr="${arg#*addr=}" ;;
			-addr|--addr) prev="$arg" ; continue ;;
			-*) ;;
			*) if [ "$prev" = "-addr" ] || [ "$prev" = "--addr" ]; then addr="$arg"; fi ;;
		esac
		prev=""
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
mcp_delay=1
mcp_restart_at=0
while :; do
	"$BIN" "$@" &
	child=$!

	# Poll both children: a plain `wait` would block sidecar restarts until the
	# app exits, so the loop re-checks both once per second.
	while kill -0 "$child" 2>/dev/null; do
		[ "$stopping" -eq 1 ] && break
		now=$(date +%s)
		if [ "$mcp_pid" -ne 0 ] && ! kill -0 "$mcp_pid" 2>/dev/null; then
			wait "$mcp_pid" 2>/dev/null || true
			mcp_pid=0
			mcp_restart_at=$((now + mcp_delay))
			echo "[ARTIFEX] $(msg "MCP runtime exited; restarting in ${mcp_delay}s" "MCP 런타임이 종료되어 ${mcp_delay}초 후 다시 시작")" >&2
			mcp_delay=$((mcp_delay * 2))
			[ "$mcp_delay" -gt "$MAX_DELAY" ] && mcp_delay=$MAX_DELAY
		fi
		if [ "$mcp_pid" -eq 0 ] && [ "$mcp_restart_at" -ne 0 ] && [ "$now" -ge "$mcp_restart_at" ]; then
			mcp_restart_at=0
			start_mcp "$@"
		fi
		sleep 1
	done

	wait "$child"
	code=$?
	if [ "$code" -gt 128 ]; then
		# A trapped signal can interrupt wait; recover the real status once.
		wait "$child" 2>/dev/null
		retry=$?
		[ "$retry" -ne 127 ] && code=$retry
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
			# A replaced adapter is only loaded by a fresh node process.
			stop_mcp
			start_mcp "$@"
			mcp_delay=1
			mcp_restart_at=0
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
