VERSION ?= v0.2.0
LDFLAGS := -s -w -X main.version=$(VERSION)
BUILD   := CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)"

.PHONY: build test lint cross linux-amd64 linux-arm64 darwin-arm64 darwin-amd64

build:
	$(BUILD) -o bin/tupley ./cmd/tupley

test:
	go test ./...

lint:
	go vet ./...

cross: linux-amd64 linux-arm64 darwin-arm64 darwin-amd64

linux-amd64:
	GOOS=linux GOARCH=amd64 $(BUILD) -o bin/tupley-linux-amd64 ./cmd/tupley

linux-arm64:
	GOOS=linux GOARCH=arm64 $(BUILD) -o bin/tupley-linux-arm64 ./cmd/tupley

darwin-arm64:
	GOOS=darwin GOARCH=arm64 $(BUILD) -o bin/tupley-darwin-arm64 ./cmd/tupley

darwin-amd64:
	GOOS=darwin GOARCH=amd64 $(BUILD) -o bin/tupley-darwin-amd64 ./cmd/tupley
