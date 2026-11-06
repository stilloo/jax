.PHONY: build test lines

build:
	go build -o bin/jax ./cmd/jax
	go build -o bin/jax-runtime-fake ./cmd/jax-runtime-fake

test:
	go vet ./...
	go test ./...

lines:
	@find cmd internal contract -name '*.go' ! -name '*_test.go' -exec cat {} + | wc -l
