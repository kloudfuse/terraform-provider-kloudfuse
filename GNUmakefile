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

# Build the release files locally (unsigned) into dist/, as the release
# workflow does for a snapshot.
release-snapshot:
	go run github.com/goreleaser/goreleaser/v2@v2.20.3 release --snapshot --clean --skip=sign
	./scripts/stage-snapshot-manifest.sh

.PHONY: fmt lint test testacc build install generate alert-fixtures release-snapshot
