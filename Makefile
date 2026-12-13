.PHONY: lint lint_fcntl test test_fcntl test_race test_race_fcntl build build_fcntl build_cross_os

default: lint test build_cross_os

fcntl: lint_fcntl test_fcntl build_fcntl

test:
	go test -v -cover ./...

test_fcntl:
	go test -v -cover -tags flock_fcntl ./...

test_race:
	CGO_ENABLED=1 go test -v -race ./...

test_race_fcntl:
	CGO_ENABLED=1 go test -v -race -tags flock_fcntl ./...

lint:
	golangci-lint run

lint_fix:
	golangci-lint run --fix

lint_fcntl:
	golangci-lint run --build-tags flock_fcntl

lint_fcntl_fix:
	golangci-lint run --build-tags flock_fcntl --fix

build:
	go build

build_fcntl:
	go build --tags flock_fcntl

build_cross_os:
	./build.sh
