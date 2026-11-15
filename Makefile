GOLANGCI_VERSION := v2.15.0
GOLANGCI_LINT := $(CURDIR)/bin/golangci-lint-$(GOLANGCI_VERSION)/golangci-lint
GOFMTBLOCKS := $(CURDIR)/bin/gofmtblocks

.PHONY: tools fmt fmt-check lint

tools: $(GOLANGCI_LINT) $(GOFMTBLOCKS)

$(GOLANGCI_LINT):
	mkdir -p "$(dir $@)"
	curl -fsSL --retry 3 "https://raw.githubusercontent.com/golangci/golangci-lint/$(GOLANGCI_VERSION)/install.sh" -o "$(dir $@)install.sh"
	sh "$(dir $@)install.sh" -b "$(dir $@)" "$(GOLANGCI_VERSION)"

$(GOFMTBLOCKS): scripts/gofmtblocks/main.go
	go build -o "$@" ./scripts/gofmtblocks

fmt: tools
	"$(GOFMTBLOCKS)" -w
	"$(GOLANGCI_LINT)" fmt ./...

fmt-check: tools
	"$(GOFMTBLOCKS)"
	"$(GOLANGCI_LINT)" fmt --diff ./...

# Full analysis requires Linux because several packages use Linux-only APIs.
lint: fmt-check
	"$(GOLANGCI_LINT)" config verify
	"$(GOLANGCI_LINT)" run ./...
