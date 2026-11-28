BINARY := bin/ptm
INSTALL_DIR ?= $(HOME)/.local/bin

.PHONY: build test vet install clean

build:
	go build -o $(BINARY) ./cmd/ptm

test:
	go test -race -v ./...

vet:
	go vet ./...

install: build
	mkdir -p $(INSTALL_DIR)
	cp $(BINARY) $(INSTALL_DIR)/ptm
	@echo "Installed ptm to $(INSTALL_DIR)/ptm"

clean:
	rm -rf bin/ coverage.out
