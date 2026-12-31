.PHONY: build test conformance dist
VERSION ?= dev
TARGETS = darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64
LDFLAGS = -s -w -X github.com/atlas-at/peerpulse/internal/relay.Version=$(VERSION)
build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/peerpulse ./cmd/peerpulse
test:
	go vet ./... && go test -race ./...
# Black-box suite; needs Python 3.10+. Install conformance/vendor/*.whl first to include the TaskParcel 0.2 checks.
conformance: build
	PEERPULSE_BIN=$(CURDIR)/bin/peerpulse python3 -m unittest discover -s conformance -v
# Release binaries, their third-party licences, the MCP bundle and SHA256SUMS in dist/.
dist:
	rm -rf dist && mkdir dist
	for t in $(TARGETS); do \
	  os=$${t%/*}; arch=$${t#*/}; ext=; [ $$os = windows ] && ext=.exe; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags="$(LDFLAGS)" -o dist/peerpulse-$$os-$$arch$$ext ./cmd/peerpulse || exit 1; \
	done
	sh scripts/notices.sh $(TARGETS) > dist/THIRD_PARTY_NOTICES.txt
	sh scripts/mcpb.sh $(VERSION)
	cd dist && (sha256sum peerpulse-* 2>/dev/null || shasum -a 256 peerpulse-*) > SHA256SUMS
