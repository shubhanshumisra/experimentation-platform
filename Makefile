# Go 1.26. ClickHouse and Redis are optional: tests use in-memory paths unless
# CLICKHOUSE_ADDR / REDIS_ADDR point at live servers.
GOTOOLCHAIN ?= go1.26.2+auto
export GOTOOLCHAIN
CH_CONTAINER = spo26-n13-clickhouse
CH_PASSWORD ?= spo26
export CLICKHOUSE_PASSWORD = $(CH_PASSWORD)

.PHONY: all build test test-integration bench simulate demo clickhouse-up clickhouse-down serve clean

all: build test simulate

build:
	go build -o bin/expctl ./cmd/expctl

test:
	go test ./...

## Full suite with the ClickHouse + Redis adapters exercised (needs Docker, redis-server).
test-integration: clickhouse-up
	CLICKHOUSE_ADDR=127.0.0.1:19000 REDIS_ADDR=127.0.0.1:6379 go test -count=1 ./...

bench:
	go test -run xxx -bench Evaluate -benchmem -count=3 ./internal/assign/

## Reproduce results/: 5000 A/A + 5000 A/B experiments at two horizons (~20 s).
simulate: build
	./bin/expctl simulate -n 5000 -users 4000 -peek 200 -effect 0.3 -seed 42 -out results
	./bin/expctl simulate -n 5000 -users 8000 -peek 200 -effect 0.3 -seed 42 -out results/horizon8000

## Load a synthetic experiment into ClickHouse through the batched logger and analyse it there.
demo: build clickhouse-up
	./bin/expctl demo -clickhouse 127.0.0.1:19000 -users 40000 -out results/clickhouse_demo.json

clickhouse-up:
	@docker start $(CH_CONTAINER) 2>/dev/null || docker run -d --name $(CH_CONTAINER) \
		-e CLICKHOUSE_PASSWORD=$(CH_PASSWORD) -p 18123:8123 -p 19000:9000 clickhouse/clickhouse-server:latest
	@for i in $$(seq 1 30); do curl -sf -u default:$(CH_PASSWORD) 'http://127.0.0.1:18123/?query=SELECT%201' >/dev/null && break; sleep 1; done

clickhouse-down:
	docker stop $(CH_CONTAINER)

serve: build
	./bin/expctl serve -addr :8089 -clickhouse 127.0.0.1:19000 -redis 127.0.0.1:6379 -auth-tokens examples/dev-tokens.json

clean:
	$(RM) -r bin
