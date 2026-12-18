GO ?= go
STATICCHECK := honnef.co/go/tools/cmd/staticcheck@v0.8.2
GOLANG_IMAGE := golang:1.27.4-bookworm

.PHONY: check fmt vet staticcheck test build proto linux-test web web-check e2e release

# vet and staticcheck run for linux as well as the host OS, so linux-only files are checked on a Mac.
check: fmt vet staticcheck test

fmt:
	@unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then echo "gofmt needed: $$unformatted"; exit 1; fi

vet:
	$(GO) vet ./...
	GOOS=linux $(GO) vet ./...

staticcheck:
	GOBIN="$(CURDIR)/bin" $(GO) install $(STATICCHECK)
	bin/staticcheck ./...
	GOOS=linux bin/staticcheck ./...

test:
	$(GO) test ./...

build:
	CGO_ENABLED=0 $(GO) build -trimpath -o bin/ ./cmd/...

proto:
	GOBIN="$(CURDIR)/bin" $(GO) install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
	protoc --plugin=protoc-gen-go=bin/protoc-gen-go --go_out=. --go_opt=module=github.com/Intrepid-Rhino-Labs/DevOpsWatchtower internal/wire/pb/watchtower.proto

linux-test:
	docker run --rm -v "$(CURDIR)":/src -w /src -e GOFLAGS=-buildvcs=false -e WATCHTOWER_COMPARE=1 $(GOLANG_IMAGE) go test ./...

# The dashboard is built into web/dist, which is committed so the Go build needs no Node.
web:
	cd web && npm ci --no-audit --no-fund && npm run build

# Fails when web/dist does not match the sources, so a change to web/src without a rebuild is caught.
web-check: web
	@changed="$$(git status --porcelain -- web/dist)"; if [ -n "$$changed" ]; then echo "web/dist is stale: $$changed"; exit 1; fi

# Browser tests in chromium, firefox and webkit at desktop and phone width, against the dev server.
e2e:
	cd web && npx playwright install chromium firefox webkit && npx playwright test

# Release tarballs and SHA256SUMS into dist/$(VERSION)/, from a clean tree: make release VERSION=v0.1.0
release:
	GO=$(GO) deploy/release.sh $(VERSION)
