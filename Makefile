APP := ocijet
PKG := ./cmd/ocijet
BIN_DIR := bin
LDFLAGS := -s -w
GO ?= go

.PHONY: all build build-amd64 build-arm64 build-all test clean

all: build-amd64

test:
	$(GO) test -v ./...

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(APP) $(PKG)

build-amd64:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/$(APP)-linux-amd64 $(PKG)

build-arm64:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/$(APP)-linux-arm64 $(PKG)

build-all: build-amd64 build-arm64

clean:
	rm -rf $(BIN_DIR) $(APP)
