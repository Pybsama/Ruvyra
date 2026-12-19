GO        ?= go
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS   := -s -w -X github.com/sonambharti/Ruvyra/pkg/version.Version=$(VERSION)
GO_IMAGE  ?= golang:1.26

.PHONY: build test test-short lint fmt run-dev docker-test docker-build compose-up tidy

build:
	CGO_ENABLED=0 $(GO) build -ldflags "$(LDFLAGS)" -o bin/ ./cmd/...

test:
	$(GO) test -race ./...

test-short:
	$(GO) test -short ./...

lint:
	$(GO) vet ./...
	$(GO) run honnef.co/go/tools/cmd/staticcheck@latest ./...

fmt:
	gofmt -s -w .

tidy:
	$(GO) mod tidy

run-dev:
	$(GO) run ./cmd/server --dev

docker-test:
	scripts/dgo.sh test -race ./...

docker-build:
	docker build -f deploy/Dockerfile.server -t ruvyra/server:$(VERSION) .

compose-up:
	docker compose -f deploy/docker-compose.yml up --build
