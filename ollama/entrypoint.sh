#!/bin/sh
set -e

# Ollama's request log is the only sign of use, so read it on its way to stdout
# and note the time of each question. Background indexing (/api/embed) does not
# count: it must not keep an otherwise unused Machine running.
LAST_USE=/tmp/last-use
LOG_PIPE=/tmp/ollama-log
rm -f "$LOG_PIPE"
mkfifo "$LOG_PIPE"
ollama serve >"$LOG_PIPE" 2>&1 &
SERVE_PID=$!
while IFS= read -r line; do
	printf '%s\n' "$line"
	case "$line" in
	*'"/api/chat"'* | *'"/api/generate"'*) date +%s >"$LAST_USE" ;;
	esac
done <"$LOG_PIPE" &

# Wait for the server to accept requests before pulling.
until ollama list >/dev/null 2>&1; do
	sleep 1
done

# Idempotent: no-op if already present on the mounted volume (survives
# machine stop/start under scale-to-zero; only re-downloads after a fresh
# volume or a model change).
ollama pull "${AI_EMBED_MODEL:-snowflake-arctic-embed:m}"

# Chat model pull is conditional (rather than hardcoded) so a box that only
# serves embeddings can leave AI_CHAT_MODEL unset — see ai/ollama_llm.go.
if [ -n "$AI_CHAT_MODEL" ]; then
	ollama pull "$AI_CHAT_MODEL"
fi

# Optional separate model for the template router. Needs a bigger box than the
# default one: gemma4 alone is about 10 GB (see docs/ai-assistant.md).
if [ -n "$AI_ROUTER_MODEL" ]; then
	ollama pull "$AI_ROUTER_MODEL"
fi

# A question is only logged when it finishes, so before stopping make sure no
# answer is being generated: inference keeps every core's thread runnable.
busy() {
	running=$(cut -d' ' -f4 /proc/loadavg 2>/dev/null | cut -d/ -f1)
	[ "${running:-0}" -ge 4 ]
}

# Stop the Machine once nobody has asked anything for IDLE_STOP_SECONDS. Exiting
# 0 stops it (the restart policy is on-failure); a backend starts it again on the
# next question or when the help menu opens.
date +%s >"$LAST_USE"
quiet=0
while kill -0 "$SERVE_PID" 2>/dev/null; do
	sleep "${IDLE_CHECK_SECONDS:-10}"
	# One quiet reading can happen mid-answer, so require several in a row.
	if busy; then quiet=0; else quiet=$((quiet + 1)); fi
	if [ $(($(date +%s) - $(cat "$LAST_USE"))) -ge "${IDLE_STOP_SECONDS:-300}" ] && [ "$quiet" -ge 6 ]; then
		echo "idle for ${IDLE_STOP_SECONDS:-300}s, stopping"
		kill "$SERVE_PID"
		wait "$SERVE_PID" || true
		exit 0
	fi
done

wait "$SERVE_PID"
