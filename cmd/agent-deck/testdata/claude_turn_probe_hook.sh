#!/bin/sh
# Hook for the Claude turn-facts probe (claude_turn_probe_e2e_test.go). It
# appends one line per event to $PROBE_LOG: the event name, the transcript's
# size and how many lines name the probe's prompt marker when the hook ran,
# then the raw payload. A Stop whose payload names PROBE-BLOCK is blocked
# once (marker file $PROBE_LOG.blocked).
payload=$(cat)
event=$(printf '%s' "$payload" | jq -r '.hook_event_name // ""')
transcript=$(printf '%s' "$payload" | jq -r '.transcript_path // ""')
size=-1
marks=-1
if [ -n "$transcript" ] && [ -f "$transcript" ]; then
	size=$(wc -c < "$transcript" | tr -d ' ')
	marks=$(grep -c 'PROBE-' "$transcript")
fi
printf '%s size=%s marks=%s payload=%s\n' "$event" "$size" "$marks" "$payload" >> "$PROBE_LOG"
if [ "$event" = "Stop" ] && [ ! -e "$PROBE_LOG.blocked" ] && [ -f "$transcript" ] && grep -q 'PROBE-BLOCK' "$transcript"; then
	: > "$PROBE_LOG.blocked"
	printf '{"decision":"block","reason":"PROBE-FEEDBACK continue once"}\n'
fi
exit 0
