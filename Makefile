VERSION ?= dev
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
	-X github.com/ardiandideyashidiq/repogo/internal/version.Version=$(VERSION) \
	-X github.com/ardiandideyashidiq/repogo/internal/version.Commit=$(COMMIT) \
	-X github.com/ardiandideyashidiq/repogo/internal/version.BuildDate=$(DATE)

.PHONY: build compress test vet fmt clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/repogo ./cmd/repogo

compress: build
	upx --best --lzma bin/repogo

test:
	go test -race -v ./...

vet:
	go vet ./...

fmt:
	gofmt -s -w .

clean:
	rm -rf bin/ coverage.out
