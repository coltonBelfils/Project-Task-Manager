BINARY := bin/ptm
INSTALL_DIR ?= $(HOME)/.local/bin

.PHONY: build test test-unit test-integration test-fuzz test-cover vet install clean

build:
	go build -o $(BINARY) ./cmd/ptm

test:
	go test -race -v ./...

test-unit:
	go test -race ./internal/model ./internal/config ./internal/db ./internal/store

test-integration:
	go test -race ./internal/api ./internal/cli ./internal/mcp

test-fuzz:
	@pkgs=$$(for f in $$(grep -rl "^func Fuzz" internal/ || true); do dirname "$$f"; done | sort -u); \
	if [ -z "$$pkgs" ]; then \
		echo "No fuzz targets found yet."; \
	else \
		for p in $$pkgs; do \
			echo "Fuzzing ./$$p..."; \
			go test -run='^$$' -fuzz=. -fuzztime=5s ./$$p || exit 1; \
		done; \
	fi

test-cover:
	go test -race -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out

vet:
	go vet ./...

install: build
	mkdir -p $(INSTALL_DIR)
	rm -f $(INSTALL_DIR)/ptm
	install -m 755 $(BINARY) $(INSTALL_DIR)/ptm
	@echo "Installed ptm to $(INSTALL_DIR)/ptm"

clean:
	rm -rf bin/ coverage.out
