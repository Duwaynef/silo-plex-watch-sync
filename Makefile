VERSION ?= $(shell sed -n 's/^[[:space:]]*"version": "\([^"]*\)",$$/\1/p' manifest.json)
BINARY := plugin
LDFLAGS := -s -w -X main.version=$(VERSION)
PLATFORMS := linux/amd64 linux/arm64
GOLANGCI_LINT ?= golangci-lint

.PHONY: build build-all checksums test test-race vet lint lint-latest manifest clean admin-assets admin-test verify

build:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-linux-amd64 .

build-all:
	mkdir -p dist
	@set -e; for platform in $(PLATFORMS); do \
	  GOOS=$${platform%%/*} GOARCH=$${platform##*/} CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-$${platform%%/*}-$${platform##*/} .; \
	done

checksums: build-all
	cd dist && sha256sum $(BINARY)-linux-amd64 $(BINARY)-linux-arm64 > checksums.txt

test:
	go test -count=1 ./...

test-race:
	go test -race -count=1 ./...

vet:
	go vet ./...

lint:
	$(GOLANGCI_LINT) run ./...

lint-latest:
	go run github.com/golangci/golangci-lint/cmd/golangci-lint@latest run ./...

manifest: build
	./dist/$(BINARY)-linux-amd64 manifest

clean:
	rm -rf dist

admin-assets:
	npm exec --yes --package=esbuild@0.25.12 -- esbuild provider/web/admin.ts --outfile=provider/web/admin.js --target=es2020

admin-test:
	node --experimental-strip-types --test provider/web/*.test.ts

verify: test test-race vet lint build-all manifest
