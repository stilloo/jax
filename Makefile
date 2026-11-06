.PHONY: build test drills lines

build:
	go build -o bin/jax ./cmd/jax
	go build -o bin/jax-runtime-fake ./cmd/jax-runtime-fake

test:
	go vet ./...
	go test ./...

drills:
	go test -count=1 ./drills/...

lines:
	@find cmd internal contract -name '*.go' ! -name '*_test.go' -exec cat {} + | wc -l
