.PHONY: default init lint pre-commit proto build test test-multipass

default: init

PROTOBUF_INSTALL_CMD = brew install protobuf
LINT_CMD = golangci-lint run -c .golangci.yml --timeout=5m
PROTOC_BASE_CMD = protoc --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative

ifeq ($(OS),Windows_NT)
	PROTOBUF_INSTALL_CMD = choco install protoc
else
	UNAME_S := $(shell uname -s)
	ifeq ($(UNAME_S),Linux)
		PROTOBUF_INSTALL_CMD = sudo apt-get update && sudo apt-get install -y protobuf-compiler
	endif
endif

init:
	$(PROTOBUF_INSTALL_CMD)
	go install github.com/goreleaser/goreleaser/v2@latest
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.10.1
	go install golang.org/x/tools/go/analysis/passes/fieldalignment/cmd/fieldalignment@v0.27.0
	go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.35.2
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.5.1

lint:
	$(LINT_CMD)

pre-commit:
	go mod tidy
	$(LINT_CMD) --fix
	make proto

proto:
	$(PROTOC_BASE_CMD) common/common.proto agent/agent.proto api/api.proto cluster/cluster.proto multipass/multipass.proto

build:
	go build -o multiverse ./cmd

test:
	go test -race -v ./...

test-multipass:
	go test -race -tags=multipass -timeout=20m -v ./integration/...
