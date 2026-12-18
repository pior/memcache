#!/bin/bash
# Run the experiments against a fresh memcached container and record the
# transcript in results/memcached-<version>.txt.
#
#   ./run_all.sh            # the version below
#   ./run_all.sh 1.6.38     # any tag of the official memcached image
#
# To run against a server you already have, use: go run . -addr host:port
# (it flushes that server first).

set -euo pipefail

version="${1:-1.6.47}"
name="memcache-spec-experiments-$$"
port=21211

cd "$(dirname "$0")"

docker run -d --rm --name "$name" -p "127.0.0.1:$port:11211" "memcached:$version" >/dev/null
trap 'docker stop "$name" >/dev/null' EXIT

for _ in $(seq 50); do
    nc -z 127.0.0.1 "$port" 2>/dev/null && break
    sleep 0.1
done

mkdir -p results
out="results/memcached-$version.txt"
status=0
go run . -addr "127.0.0.1:$port" > "$out" || status=$?
tail -1 "$out"
echo "transcript: $out"
exit "$status"
