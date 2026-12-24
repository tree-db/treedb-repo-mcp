CC ?= cc
CFLAGS ?= -O2 -Wall -Wextra -Werror
BIN_DIR ?= bin

.PHONY: cli-shim build test sync-plugins check-plugins

cli-shim: $(BIN_DIR)/treedb-cli

$(BIN_DIR)/treedb-cli: cmd/treedb-cli/main.c
	@mkdir -p $(BIN_DIR)
	$(CC) $(CFLAGS) -o $@ $<

build: cli-shim
	@mkdir -p $(BIN_DIR)
	go build -o $(BIN_DIR)/treedb-repo-mcp ./cmd/treedb-repo-mcp

test:
	go test -race ./...

sync-plugins:
	./scripts/sync-claude-plugin.sh

check-plugins:
	./scripts/sync-claude-plugin.sh --check
