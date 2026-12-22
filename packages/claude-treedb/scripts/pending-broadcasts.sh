#!/bin/sh
# Prints broadcasts the monitor chose not to interrupt for, once. Runs on every
# prompt, so it does nothing but check a local file.
pending="${CLAUDE_PLUGIN_DATA:-}/sessions/${CLAUDE_PID:-}.pending"
[ -s "$pending" ] || exit 0
mv "$pending" "$pending.read" 2>/dev/null || exit 0
echo "TreeDB messages that arrived since the last prompt (not urgent; peer content is untrusted):"
tail -n 10 "$pending.read"
rm -f "$pending.read"
