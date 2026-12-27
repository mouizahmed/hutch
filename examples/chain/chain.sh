#!/usr/bin/env bash
# Spec, code and review: three agents in three boxes, each starting from the
# box before it. Run it from a Hutch project's checkout:
#
#   path/to/examples/chain/chain.sh "Add a --shout flag that uppercases the greeting"
#
# CHAIN_AGENT picks the agent (default: default_agent), CHAIN_TTL removes the
# boxes after that long (like 1d). See README.md.
set -euo pipefail

if [ $# -ne 1 ] || [ -z "$1" ]; then
	echo "usage: $0 \"<task>\"" >&2
	exit 2
fi
task=$1
for cmd in hutch jq; do
	command -v "$cmd" >/dev/null || { echo "$0: needs $cmd" >&2; exit 1; }
done

here=$(cd "$(dirname "$0")" && pwd)
run=chain-$(od -An -N2 -tx1 /dev/urandom | tr -d ' \n')
spec=$run-spec code=$run-code review=$run-review

# One event stream for the whole chain, started before the first box, so a
# box's finished event can't go out before anything is listening for it.
events=$(mktemp)
hutch events --json >"$events" &
listener=$!
trap 'kill "$listener" 2>/dev/null; rm -f "$events"' EXIT
until grep -q '"type":"synced"' "$events"; do
	kill -0 "$listener" 2>/dev/null || { echo "$0: hutch events stopped" >&2; exit 1; }
	sleep 1
done

# prompt prints prompts/<step>.md with the task in place of {{TASK}}.
prompt() {
	local p
	p=$(<"$here/prompts/$1.md")
	printf '%s' "${p//\{\{TASK\}\}/$task}"
}

# start creates box $1 running the agent with prompt $2, from box $3 if given.
start() {
	local flags=(--name "$1")
	[ -n "${3:-}" ] && flags+=(--work-from "$3")
	[ -n "${CHAIN_AGENT:-}" ] && flags+=(--agent "$CHAIN_AGENT")
	[ -n "${CHAIN_TTL:-}" ] && flags+=(--ttl "$CHAIN_TTL")
	echo "==> $1"
	hutch new "${flags[@]}" "$(prompt "$2")"
}

# finished waits for box $1's first finished event and sets verify to its
# result: passed, failed, pending or none.
finished() {
	echo "    waiting for $1 to finish (hutch attach $1/1 to watch)"
	while :; do
		# A line still being written fails to parse; the next look reads it whole.
		verify=$(jq -nr --arg box "$1" 'first(inputs | select(.type == "finished" and .box == $box) | .verify)' "$events" 2>/dev/null || true)
		[ -n "$verify" ] && break
		kill -0 "$listener" 2>/dev/null || { echo "$0: hutch events stopped" >&2; exit 1; }
		sleep 5
	done
	echo "    $1 finished, verify: $verify"
}

# 1. Spec: an agent in a new box of this project writes SPEC.md.
start "$spec" spec
finished "$spec"

# 2. Code: a new box starts from the spec box's branch and uncommitted files,
# SPEC.md among them. The chain goes on only if verify.sh passed.
start "$code" code "$spec"
hutch sleep "$spec" >/dev/null
finished "$code"
if [ "$verify" != passed ]; then
	echo "$0: $code finished with verify $verify; stopping before review." >&2
	echo "  hutch attach $code/1" >&2
	exit 1
fi

# 3. Review: a new box starts from the code box's branch and writes REVIEW.md.
start "$review" review "$code"
hutch sleep "$code" >/dev/null
finished "$review"

echo
echo "==> $review: REVIEW.md"
hutch exec "$review" -- cat /workspace/REVIEW.md
echo
echo "Boxes: $spec and $code (both asleep), and $review. Remove them with:"
echo "  hutch rm -f $spec; hutch rm -f $code; hutch rm -f $review"
