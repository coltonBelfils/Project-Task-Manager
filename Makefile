BINARY := bin/ptm
INSTALL_DIR ?= $(HOME)/.local/bin

# The race detector cannot run on 16K-page Linux kernels (Raspberry Pi 5: 47-bit addresses).
ifeq ($(shell uname -s)-$(shell getconf PAGESIZE),Linux-16384)
RACE ?=
else
RACE ?= -race
endif

.PHONY: build build-link install-link publish-link deploy build-lambda test test-unit test-integration test-fuzz test-e2e test-cover vet lint install clean \
	aws-deploy aws-restore aws-backup aws-info aws-user aws-token aws-destroy

build:
	go build -o $(BINARY) ./cmd/ptm

# ptm-link, the local messaging client, for this machine.
build-link:
	go build -o bin/ptm-link ./cmd/ptm-link

# The ptm-link programs the server hands out at /link/ (curl -fsSL <server>/link/install.sh | sh).
# They live in link/ next to the server's database.
LINK_DIR ?= $(HOME)/.local/share/ptm/link
LINK_TARGETS := linux-arm64 linux-amd64 darwin-arm64 darwin-amd64

publish-link:
	mkdir -p bin/link $(LINK_DIR)
	for t in $(LINK_TARGETS); do \
		GOOS=$${t%-*} GOARCH=$${t#*-} CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o bin/link/ptm-link-$$t ./cmd/ptm-link || exit 1; \
		install -m 644 bin/link/ptm-link-$$t $(LINK_DIR)/.ptm-link-$$t.new && mv -f $(LINK_DIR)/.ptm-link-$$t.new $(LINK_DIR)/ptm-link-$$t || exit 1; \
	done
	@echo "Published ptm-link for $(LINK_TARGETS) in $(LINK_DIR)"

install-link: build-link
	mkdir -p $(INSTALL_DIR)
	rm -f $(INSTALL_DIR)/ptm-link
	install -m 755 bin/ptm-link $(INSTALL_DIR)/ptm-link
	@echo "Installed ptm-link to $(INSTALL_DIR)/ptm-link. Set it up with: ptm-link setup --server URL"

# Lambda binary (linux/arm64, provided.al2023). deploy/aws/ptm-aws.sh builds this itself.
build-lambda:
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -buildid=" -o bin/lambda/bootstrap ./cmd/ptm-lambda

test:
	go test $(RACE) -v ./...

test-unit:
	go test $(RACE) ./internal/model ./internal/config ./internal/db ./internal/store

test-integration:
	go test $(RACE) ./internal/api ./internal/cli ./internal/mcp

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

# Web UI in headless Chromium, against a temporary database. Needs Node 22+ and Chromium.
test-e2e: build
	node e2e/webui.mjs

test-cover:
	go test $(RACE) -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out

vet:
	@unformatted="$$(gofmt -l ./cmd ./internal)"; if [ -n "$$unformatted" ]; then echo "gofmt needed (run gofmt -w on these):"; echo "$$unformatted"; exit 1; fi
	go vet ./...

# Static analysis beyond go vet: staticcheck, and deadcode for functions nothing (tests
# included) reaches. Separate from vet because the first run downloads the pinned tools.
# deadcode needs GOROOT to match the toolchain go.mod selects, or it cannot type-check std.
STATICCHECK_VERSION ?= v0.8.2
DEADCODE_VERSION ?= v0.54.0

lint:
	go run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) ./...
	@out="$$(GOROOT=$$(go env GOROOT) go run golang.org/x/tools/cmd/deadcode@$(DEADCODE_VERSION) -test ./...)" || exit 1; \
	if [ -n "$$out" ]; then echo "Unreachable functions (delete them or use them):"; echo "$$out"; exit 1; fi

install: build
	mkdir -p $(INSTALL_DIR)
	rm -f $(INSTALL_DIR)/ptm
	install -m 755 $(BINARY) $(INSTALL_DIR)/ptm
	@echo "Installed ptm to $(INSTALL_DIR)/ptm"

# Deploy to the machine that hosts the ptm server (systemd --user services): check, install ptm
# and ptm-link, publish the ptm-link builds that every computer's ptm-link updates itself to,
# then restart the services this machine has and fail unless they are all running.
DEPLOY_SERVICES ?= ptm-mcp ptm-web ptm-link

deploy:
	go vet ./...
	go test ./...
	$(MAKE) install install-link publish-link
	@services=""; has_link=0; for s in $(DEPLOY_SERVICES); do \
		systemctl --user cat $$s >/dev/null 2>&1 && { services="$$services $$s"; [ "$$s" = "ptm-link" ] && has_link=1; }; \
	done; \
	if [ "$$has_link" = "1" ]; then $(INSTALL_DIR)/ptm-link hooks || exit 1; fi; \
	if [ -z "$$services" ]; then echo "No ptm services here: installed and published only."; exit 0; fi; \
	echo "Restarting:$$services"; \
	systemctl --user restart $$services || exit 1; \
	sleep 2; failed=""; \
	for s in $$services; do systemctl --user is-active --quiet $$s || failed="$$failed $$s"; done; \
	if [ -n "$$failed" ]; then echo "Not running:$$failed (see journalctl --user -u <service>)" >&2; exit 1; fi; \
	echo "Deployed. Running:$$services. Every ptm-link updates itself to the new build within a minute."

clean:
	rm -rf bin/ coverage.out deploy/aws/.build

# Hosted MCP server on AWS (Lambda + Function URL + EFS). Uses your AWS CLI credentials;
# pick them with AWS_PROFILE=... and pass extra flags with ARGS="--region us-east-1".
# See deploy/aws/README.md.
aws-deploy:
	deploy/aws/ptm-aws.sh deploy $(ARGS)

aws-restore:
	deploy/aws/ptm-aws.sh restore $(ARGS)

aws-backup:
	deploy/aws/ptm-aws.sh backup $(ARGS)

aws-info:
	deploy/aws/ptm-aws.sh info $(ARGS)

# Manage hosted users and tokens as the deployment's admin, e.g.
#   make aws-user ARGS="add alice"   make aws-token ARGS="create --user alice --name laptop"
aws-user:
	deploy/aws/ptm-aws.sh user $(ARGS)

aws-token:
	deploy/aws/ptm-aws.sh token $(ARGS)

aws-destroy:
	deploy/aws/ptm-aws.sh destroy $(ARGS)
