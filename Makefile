VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/mouizahmed/hutch/internal/version.Version=$(VERSION)

.PHONY: build linux test race fuzz vet lint vuln check clean images kernel layer compat

build:
	go build -trimpath -ldflags '$(LDFLAGS)' -o bin/ ./cmd/...

# hutch-guest must be static to run in any guest image.
linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/linux-amd64/ ./cmd/hutchd ./cmd/hutch-guest ./cmd/hutch
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/linux-arm64/ ./cmd/hutchd ./cmd/hutch-guest ./cmd/hutch

test:
	go test ./...

race:
	sh scripts/race.sh

# A short run of every fuzz target; FUZZTIME sets how long each runs.
fuzz:
	sh scripts/fuzz-smoke.sh

vet:
	go vet ./...
	@for os in darwin windows; do GOOS=$$os go vet ./cmd/hutch ./internal/agents ./internal/config ./internal/release || exit 1; done

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.8.0 ./...

# The rules in .golangci.yml: dead code, unused results, lost error chains,
# switches that miss a case.
lint:
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...

check: vet lint test vuln

# Builds every guest in compat/guests.txt and tests the current client against it.
compat:
	docker run --rm --privileged -v $(CURDIR):/src -w /src golang@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f compat/run.sh

images: kernel layer

kernel:
	images/kernel/build.sh dist/images

# Terminfo for images that lack it.
layer:
	images/layer/build.sh dist/images x86_64

clean:
	rm -rf bin dist
