BINARY := bin/ptm
INSTALL_DIR ?= $(HOME)/.local/bin

.PHONY: build build-lambda test test-unit test-integration test-fuzz test-cover vet install clean \
	aws-deploy aws-restore aws-backup aws-info aws-user aws-token aws-destroy

build:
	go build -o $(BINARY) ./cmd/ptm

# Lambda binary (linux/arm64, provided.al2023). deploy/aws/ptm-aws.sh builds this itself.
build-lambda:
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -buildid=" -o bin/lambda/bootstrap ./cmd/ptm-lambda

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
