GOLANGCI_VERSION := v2.15.0
GOLANGCI_LINT := $(CURDIR)/bin/golangci-lint-$(GOLANGCI_VERSION)/golangci-lint
GOFMTBLOCKS := $(CURDIR)/bin/gofmtblocks

.PHONY: tools fmt fmt-changed fmt-staged fmt-check lint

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

fmt-changed fmt-staged: tools
	python3 scripts/format_go.py "$@" "$(GOFMTBLOCKS)" "$(GOLANGCI_LINT)"

fmt-check: tools
	"$(GOFMTBLOCKS)"
	"$(GOLANGCI_LINT)" fmt --diff ./...

# Full analysis requires Linux because several packages use Linux-only APIs.
lint: fmt-check
	"$(GOLANGCI_LINT)" config verify
	"$(GOLANGCI_LINT)" run ./...

# Full check stays strict. Incremental checks reject new and worsening violations.
.PHONY: check check-changed check-staged check-test

bin/archcheck: $(wildcard scripts/archcheck/*.go) go.mod
	mkdir -p bin
	go build -o "$@" ./scripts/archcheck

bin/arch-tools/.ready: scripts/archcheck/tools.json scripts/archcheck/install.py
	python3 scripts/archcheck/install.py
	touch "$@"

# Finish formatting before building the checker, including under make -j.
check: fmt
check-changed: fmt-changed
check check-changed:
	$(MAKE) --no-print-directory bin/archcheck bin/arch-tools/.ready
	python3 scripts/archcheck/check.py --behavior $(if $(filter check-changed,$@),--changed) $(if $(BASELINE),--baseline "$(BASELINE)") $(if $(BASE_REF),--base-ref "$(BASE_REF)") $(if $(CHECK_OUT),--out "$(CHECK_OUT)")

check-staged: bin/archcheck bin/arch-tools/.ready
	python3 scripts/archcheck/check.py --behavior --staged --changed --out bin/check-staged

check-test: bin/archcheck bin/arch-tools/.ready
	python3 -m unittest discover -s scripts/archcheck -p 'test_*.py'

# Observe actual database transitions only in the Linux test binaries.
.PHONY: check-state
check-state:
	python3 scripts/archcheck/observe.py
