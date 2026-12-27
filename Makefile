# Go 1.26. MongoDB and Redis are optional: tests use in-memory paths unless
# MONGO_URI / REDIS_ADDR point at live servers.
GOTOOLCHAIN ?= go1.26.2+auto
export GOTOOLCHAIN

.PHONY: all build test test-integration bench serve clean

all: build test

build:
	go build -o bin/expctl ./cmd/expctl

test:
	go test ./...

## Full suite with the MongoDB config store and Redis bus exercised (needs both running).
test-integration:
	MONGO_URI=mongodb://127.0.0.1:27017 REDIS_ADDR=127.0.0.1:6379 go test -count=1 ./...

bench:
	go test -run xxx -bench Evaluate -benchmem -count=3 ./internal/assign/

serve: build
	./bin/expctl serve -addr :8089 -redis 127.0.0.1:6379 -mongo mongodb://127.0.0.1:27017 -oauth-clients examples/dev-oauth-clients.json

clean:
	$(RM) -r bin
