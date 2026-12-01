.PHONY: build pricing install test vet fmt lint cyclo check ci

build: pricing
	go build -o goccc .

build-windows: pricing
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o goccc.exe .

# Refresh pricing.json with the goccc built last time, so the new build embeds current prices
# Non-fatal: offline, or a binary older than --update, still builds
pricing:
	@if [ -x ./goccc ]; then \
		./goccc --update || echo "WARNING - pricing update failed; building with the current pricing.json"; \
	else \
		echo "INFO - ./goccc not found; skipping pricing update (the next make build will run it)"; \
	fi

install:
	go install .

test:
	go test -race ./...

vet:
	go vet ./...

fmt:
	@test -z "$$(gofmt -s -l .)" || (echo "gofmt -s found issues:"; gofmt -s -l .; exit 1)

lint:
	golangci-lint run

cyclo:
	@test -z "$$(gocyclo -over 15 $$(find . -name '*.go' ! -name '*_test.go'))" || \
		(echo "gocyclo found functions with complexity > 15:"; \
		gocyclo -over 15 $$(find . -name '*.go' ! -name '*_test.go'); exit 1)

check: vet fmt test lint cyclo

ci: check install
