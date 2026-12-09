.PHONY: build test lint

VERSION ?= dev

build:
	go build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/repo-runner-controller ./cmd/service

test:
	go test -race ./...

lint:
	gofmt -l . | (! grep .)
	go vet ./...
	helm lint charts/repo-runner-controller
