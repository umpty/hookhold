#!/usr/bin/env bash
set -euo pipefail

if [ ! -d cmd ]; then
  exit 0
fi

for platform in "$@"; do
  GOOS=${platform%/*} GOARCH=${platform#*/} CGO_ENABLED=0 go list -deps \
    -f '{{with .Module}}{{if not .Main}}{{.Path}}{{"\t"}}{{.Version}}{{"\t"}}see below{{"\t"}}{{.Dir}}{{"\t"}}{{end}}{{end}}' ./cmd/...
done | awk 'NF' | sort -u

root=$(go env GOROOT)
if [ ! -f "$root/LICENSE" ]; then
  root=${root%/*}
fi
printf 'Go standard library\t%s\tBSD-3-Clause\t%s\t\n' "$(go env GOVERSION)" "$root/LICENSE"
