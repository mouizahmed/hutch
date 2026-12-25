#!/bin/sh
# Runs every test under the race detector. The server's take longer than all the
# others together, and past go test's 10 minutes in one process on a CI machine,
# so they run in $RACE_PARTS parts (default 4) side by side.
set -eu
parts=${RACE_PARTS:-4}
server=./internal/server
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

go test -race $(go list ./... | grep -v '/internal/server$') &
others=$!
go test -race -c -o "$tmp/server.test" "$server"
(cd "$server" && "$tmp/server.test" -test.list .) | grep -E '^(Test|Fuzz|Example)' >"$tmp/tests"

pids=
i=0
while [ "$i" -lt "$parts" ]; do
	run=$(awk -v n="$parts" -v i="$i" 'NR % n == i' "$tmp/tests" | paste -sd '|' -)
	(cd "$server" && exec "$tmp/server.test" -test.timeout 10m -test.run "^($run)\$") >"$tmp/part$i" 2>&1 &
	pids="$pids $!"
	i=$((i + 1))
done

failed=0
i=0
for pid in $pids; do
	if wait "$pid"; then
		echo "ok	$server part $((i + 1)) of $parts"
	else
		failed=1
		cat "$tmp/part$i"
		echo "FAIL	$server part $((i + 1)) of $parts"
	fi
	i=$((i + 1))
done
wait "$others" || failed=1
echo "$(wc -l <"$tmp/tests") tests of $server ran in $parts parts"
exit "$failed"
