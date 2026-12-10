#!/bin/sh
# Runs every Go fuzz target for a short time ($FUZZTIME, default 10s each).
# go test -fuzz takes one target in one package per run, so this finds them all.
set -eu
fuzztime=${FUZZTIME:-10s}
found=0
for file in $(git ls-files '*_test.go'); do
	for target in $(sed -n 's/^func \(Fuzz[A-Za-z0-9_]*\)(.*/\1/p' "$file"); do
		found=$((found + 1))
		echo "== ./$(dirname "$file") $target"
		go test "./$(dirname "$file")" -run '^$' -fuzz "^${target}\$" -fuzztime "$fuzztime"
	done
done
if [ "$found" -eq 0 ]; then
	echo "no fuzz targets found" >&2
	exit 1
fi
echo "$found fuzz targets ran"
