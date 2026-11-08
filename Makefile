.PHONY: build test drills lines

build:
	go build -o bin/jax ./cmd/jax
	go build -o bin/jax-runtime-fake ./cmd/jax-runtime-fake
	go build -o bin/jax-runtime-rex ./cmd/jax-runtime-rex
	go build -o bin/jax-forge-git ./cmd/jax-forge-git
	go build -o bin/jax-forge-github ./cmd/jax-forge-github

test:
	go vet ./...
	go test ./...

drills:
	go test -count=1 ./drills/...

lines:
	@find cmd internal contract -name '*.go' ! -name '*_test.go' -exec cat {} + | wc -l
