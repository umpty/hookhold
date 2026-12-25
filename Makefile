COVERAGE ?= 90
COOLDOWN ?= 7
SCAN ?= package
WITHOUT_CGO ?=
SHELL := bash
recorded = jq --argjson recorded "$$(cat .github/licenses.json 2> /dev/null || echo '{}')" -f .github/recorded.jq
PLATFORMS ?= linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64

.PHONY: check setup fmt lint test audit lock build sbom notices

GOLANGCI_LINT_VERSION := v2.16.0
GOVULNCHECK_VERSION := v1.11.0
CYCLONEDX_GOMOD_VERSION := v1.12.0

export GOTOOLCHAIN := go$(shell cat .go-version)
export GOENV := off
export GOFLAGS := -mod=readonly
export GOPROXY := https://proxy.golang.org
export GOSUMDB := sum.golang.org
export GOPRIVATE :=
export GONOPROXY :=
export GONOSUMDB :=
export GOINSECURE :=
export GOWORK := off

TOOLS := .tools/$(GOTOOLCHAIN)
EXE := $(if $(filter Windows_NT,$(OS)),.exe)
GOLANGCI_LINT := $(TOOLS)/golangci-lint-$(GOLANGCI_LINT_VERSION)/golangci-lint$(EXE)
GOVULNCHECK := $(TOOLS)/govulncheck-$(GOVULNCHECK_VERSION)/govulncheck$(EXE)
CYCLONEDX_GOMOD := $(TOOLS)/cyclonedx-gomod-$(CYCLONEDX_GOMOD_VERSION)/cyclonedx-gomod$(EXE)
INSTALL = GOBIN="$(CURDIR)/$(@D)" CGO_ENABLED=0 go install
SYSTEMS = $(sort $(foreach platform,$(PLATFORMS),$(firstword $(subst /, ,$(platform)))))

check: lint test audit

setup: $(GOLANGCI_LINT) $(GOVULNCHECK) $(CYCLONEDX_GOMOD)

$(GOLANGCI_LINT):
	$(INSTALL) github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

$(GOVULNCHECK):
	$(INSTALL) golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)

$(CYCLONEDX_GOMOD):
	$(INSTALL) github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@$(CYCLONEDX_GOMOD_VERSION)

fmt: $(GOLANGCI_LINT)
	go fix ./...
	$(GOLANGCI_LINT) fmt

lint: $(GOLANGCI_LINT)
	for module in $$(git ls-files '*/go.mod' ':!*testdata/*'); do test -f "$$(dirname "$$module")/Makefile" || { echo "$$module is a second module without a Makefile, so nothing checks it"; exit 1; }; done
	go mod tidy -diff
	for system in $(SYSTEMS); do GOOS=$$system go vet ./... && GOOS=$$system $(GOLANGCI_LINT) run || exit 1; done
	set -o pipefail; test ! -d cmd || for platform in $(PLATFORMS); do GOOS=$${platform%/*} GOARCH=$${platform#*/} CGO_ENABLED=1 go list -deps -f '{{if and .CgoFiles (not .Standard)}}{{.ImportPath}} '$$platform'{{end}}' ./cmd/... || exit 1; done | awk -v checked="$(WITHOUT_CGO)" 'BEGIN { split(checked, names); for (i in names) works[names[i]] } NF && !($$1 in works) { on[$$1] = on[$$1] " " $$2 } END { for (name in on) { print name " needs cgo on" on[name] ", and the release is built without cgo"; found = 1 } if (found) print "First build with CGO_ENABLED=0 and run what uses the package. If it works, add the package to WITHOUT_CGO in project.mk"; exit found }'

test:
	go test -race -shuffle=on -covermode=atomic -coverpkg=./... -coverprofile=coverage.txt ./...
	go tool cover -func=coverage.txt | awk -v floor=$(COVERAGE) '$$1 == "total:" { print; ok = $$3 + 0 >= floor } END { if (!ok) { print "coverage is below " floor " percent"; exit 1 } }'

audit: $(GOVULNCHECK) $(CYCLONEDX_GOMOD) notices
	for system in $(SYSTEMS); do GOOS=$$system $(GOVULNCHECK) -scan $(SCAN) -test ./... || exit 1; done
	$(CYCLONEDX_GOMOD) mod -json -licenses -assert-licenses -output $(TOOLS)/licenses.json
	set -o pipefail; $(recorded) $(TOOLS)/licenses.json | jq -f .github/licenses.jq

lock:
	go mod tidy
	modules=$$(go list -m -f '{{if .Time}}{{.Time.Unix}} {{.Path}} {{.Version}}{{end}}' all) && echo "$$modules" | awk -v now=$$(date +%s) -v days=$(COOLDOWN) 'NF && $$1 > now - days * 86400 { print $$2, $$3, "is less than " days " days old"; young = 1 } END { exit young }'

build:
	rm -rf dist
	test ! -d cmd || for platform in $(PLATFORMS); do GOOS=$${platform%/*} GOARCH=$${platform#*/} CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "dist/$${platform%/*}-$${platform#*/}/" ./cmd/... || exit 1; done

notices:
	set -o pipefail; .github/shipped.sh $(PLATFORMS) | .github/notices.sh NOTICES

sbom: $(CYCLONEDX_GOMOD)
	mkdir -p dist
	$(CYCLONEDX_GOMOD) mod -json -licenses -std -type $(if $(wildcard cmd),application,library) -output-version 1.6 -output dist/hookhold.cdx.json

-include project.mk
