PLAYWRIGHT := mcr.microsoft.com/playwright@sha256:d25b33f3d4d72b7cdc149823ebe8ced8df5d9cd2ceb543cfc92e1bfac071d2e5

.PHONY: extra screens

extra:
	HOOKHOLD_KILLS=60 HOOKHOLD_BUDGETS=1 go test -count=1 -v -timeout 30m -run 'Killed|FullDisk|Budgets' ./cmd/hookhold
	go test -run '^$$' -fuzz FuzzHeadIsWhatTheServerParsed -fuzztime 90s ./internal/wire
	go test -run '^$$' -fuzz FuzzAnyRequestIsStoredOrRefused -fuzztime 90s ./internal/intake

screens:
	CGO_ENABLED=0 GOOS=linux go build -o dist/screens/hookhold ./cmd/hookhold
	docker run --rm --ipc=host --volume "$(CURDIR):/project:ro" --volume "$(CURDIR)/dist/screens:/work" $(PLAYWRIGHT) \
		sh -c 'cd /work && npm install --silent --no-audit --no-fund playwright@1.65.2 axe-core@4.14.1 && node /project/scripts/screens.mjs /work/hookhold /work /work/shots'
