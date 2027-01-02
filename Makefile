VERSION ?= v0.3.2
LDFLAGS := -s -w -X main.version=$(VERSION)
BUILD   := CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)"

.PHONY: build test lint cross linux-amd64 linux-arm64 darwin-arm64 darwin-amd64 windows-amd64 windows-arm64

build:
	$(BUILD) -o bin/tupley ./cmd/tupley

test:
	go test ./...

lint:
	go vet ./...

cross: linux-amd64 linux-arm64 darwin-arm64 darwin-amd64 windows-amd64 windows-arm64

linux-amd64:
	GOOS=linux GOARCH=amd64 $(BUILD) -o bin/tupley-linux-amd64 ./cmd/tupley

linux-arm64:
	GOOS=linux GOARCH=arm64 $(BUILD) -o bin/tupley-linux-arm64 ./cmd/tupley

darwin-arm64:
	GOOS=darwin GOARCH=arm64 $(BUILD) -o bin/tupley-darwin-arm64 ./cmd/tupley

darwin-amd64:
	GOOS=darwin GOARCH=amd64 $(BUILD) -o bin/tupley-darwin-amd64 ./cmd/tupley

windows-amd64:
	GOOS=windows GOARCH=amd64 $(BUILD) -o bin/tupley-windows-amd64.exe ./cmd/tupley

windows-arm64:
	GOOS=windows GOARCH=arm64 $(BUILD) -o bin/tupley-windows-arm64.exe ./cmd/tupley
