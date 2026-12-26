#!/bin/sh
set -eu

commit=${1:?usage: strangers.sh <commit> [test]}
attacks=${2:-Stalled}
tests=$(cd "$(dirname "$0")/.." && pwd)/cmd/hookhold/strangers_test.go

docker run --rm --cpus 2 --memory 2g --ulimit nofile=60000 --env COMMIT="$commit" --env ATTACKS="$attacks" \
	--volume "$tests:/strangers_test.go:ro" golang:1.27-trixie sh -euc '
		git clone --quiet https://github.com/umpty/hookhold /hookhold
		cd /hookhold
		git checkout --quiet "$COMMIT"
		cp /strangers_test.go cmd/hookhold/
		go test -c -o /attack ./cmd/hookhold 2> /dev/null
		cd cmd/hookhold
		/attack -test.v -test.run "$ATTACKS" | grep -E "ones: |parallel: |address: |^ *--- "
	'
