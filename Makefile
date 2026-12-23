BITCOIN_BIN_DIR ?= $(CURDIR)/.bin

.PHONY: check-lint
check-lint:
	@which golangci-lint > /dev/null || (echo "golangci-lint is not installed. Please install and try again."; exit 1)

.PHONY: check-go
check-go:
	@which go > /dev/null || (echo "Go is not installed. Please install and try again."; exit 1)

.PHONY: lint
lint: check-lint
	golangci-lint run --config .golangci.yml

.PHONY: build
build: check-go
	go build ./...

.PHONY: unit-test
unit-test: check-go
	go test -timeout 20m -race -shuffle=on -coverprofile coverage.out ./...

# Runs the tests tagged `integration` (their names contain "Integration") against Bitcoin Core in regtest.
# The tests attach to the node in BITCOIN_REGTEST_RPC_URL when it is set; otherwise each test
# starts its own bitcoind from BITCOIND_BINARY or PATH (see `make install-bitcoind`).
.PHONY: integration-test
integration-test: check-go
	go test -tags integration -count=1 -timeout 20m -race -run Integration ./...

# Downloads the pinned Bitcoin Core release into $(BITCOIN_BIN_DIR) and verifies it.
.PHONY: install-bitcoind
install-bitcoind:
	./scripts/install-bitcoind.sh "$(BITCOIN_BIN_DIR)"

# Downloads the pinned ord release into $(BITCOIN_BIN_DIR). Set ORD_BINARY to the path it prints and the
# integration tests also compare the rune balances with ord. Needs glibc 2.38 or newer.
.PHONY: install-ord
install-ord:
	./scripts/install-ord.sh "$(BITCOIN_BIN_DIR)"
