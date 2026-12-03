default: fmt lint install generate

build:
	go build -v ./...

install: build
	go install -v ./...

lint:
	golangci-lint run

generate:
	cd tools; go generate ./...

fmt:
	gofmt -s -w -e .

test:
	go test -v -cover -timeout=120s -parallel=10 ./...

# Regenerates the kloudfuse_alert parity fixtures from a firebird checkout
# (tools/alert-fixtures/README.md). Not part of test or CI.
FIREBIRD ?= ../firebird
alert-fixtures:
	tools/alert-fixtures/run.sh $(FIREBIRD)

testacc:
	TF_ACC=1 go test -v -cover -timeout 120m ./...

.PHONY: fmt lint test testacc build install generate alert-fixtures
