.PHONY: build test lines

build:
	go build -o bin/jax ./cmd/jax

test:
	go vet ./...
	go test ./...

lines:
	@find cmd internal contract -name '*.go' ! -name '*_test.go' -exec cat {} + | wc -l
