APP := ocijet
PKG := ./cmd/ocijet
BIN_DIR := bin
LDFLAGS := -s -w
GO ?= go

.PHONY: all build build-amd64 build-arm64 build-all package test check clean

all: build-amd64

test:
	$(GO) test -v ./...

check:
	@test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; exit 1; }
	$(GO) vet ./...
	$(GO) test -race ./...

build:
	CGO_ENABLED=0 $(GO) build -buildvcs=false -trimpath -ldflags="$(LDFLAGS)" -o $(APP) $(PKG)

build-amd64:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -buildvcs=false -trimpath -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/$(APP)-linux-amd64 $(PKG)

build-arm64:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -buildvcs=false -trimpath -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/$(APP)-linux-arm64 $(PKG)

build-all: build-amd64 build-arm64

# Only the executable goes into a release. Normalize owner, mode and time
# so local usernames and build timestamps never become archive metadata.
package: build-all
	@set -eu; \
	version=$$($(GO) run $(PKG) version | cut -d' ' -f2); \
	test -n "$$version"; \
	mkdir -p $(BIN_DIR)/release; \
	cd $(BIN_DIR); \
	for arch in amd64 arm64; do \
		tar --owner=0 --group=0 --numeric-owner --mtime=@0 --mode=0755 \
			--transform='s/^.*/ocijet/' -czf "release/ocijet-$$version-linux-$$arch.tar.gz" "ocijet-linux-$$arch"; \
	done; \
	cd release; \
	sha256sum "ocijet-$$version-linux-amd64.tar.gz" "ocijet-$$version-linux-arm64.tar.gz" > SHA256SUMS.txt; \
	sha256sum --check SHA256SUMS.txt

clean:
	rm -rf $(BIN_DIR) $(APP)
