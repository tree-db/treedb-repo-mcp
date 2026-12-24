CC ?= cc
CFLAGS ?= -O2 -Wall -Wextra -Werror
BIN_DIR ?= bin

.PHONY: cli-shim dashboard build build-go-only test sync-plugins check-plugins

cli-shim: $(BIN_DIR)/treedb-cli

$(BIN_DIR)/treedb-cli: cmd/treedb-cli/main.c
	@mkdir -p $(BIN_DIR)
	$(CC) $(CFLAGS) -o $@ $<

dashboard:
	@if [ ! -f web/dashboard/node_modules/.package-lock.json ] || [ web/dashboard/package-lock.json -nt web/dashboard/node_modules/.package-lock.json ]; then \
		npm --prefix web/dashboard ci --ignore-scripts; \
	fi
	npm --prefix web/dashboard run build

build: dashboard cli-shim
	@mkdir -p $(BIN_DIR)
	GOWORK=off go build -o $(BIN_DIR)/treedb-repo-mcp ./cmd/treedb-repo-mcp

build-go-only: cli-shim
	@mkdir -p $(BIN_DIR)
	GOWORK=off go build -o $(BIN_DIR)/treedb-repo-mcp ./cmd/treedb-repo-mcp

test: dashboard
	GOWORK=off go test -race ./...

sync-plugins:
	./scripts/sync-claude-plugin.sh

check-plugins:
	./scripts/sync-claude-plugin.sh --check
