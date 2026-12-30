.PHONY: all host cli relay relay-linux-amd64 connector check check-host check-relay check-connector fixture contract bench bench-link bench-codecs bench-usage bench-levels check-web

all: host relay connector

host: cli
	go -C host build -trimpath -o ../bin/turngate-host ./cmd/turngate-host

cli:
	go -C host build -trimpath -o ../bin/turngate ./cmd/turngate

relay:
	go -C relay build -trimpath -o ../bin/turngate-relay ./cmd/turngate-relay

relay-linux-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go -C relay build -trimpath -ldflags="-s -w" -o ../bin/turngate-relay-linux-amd64 ./cmd/turngate-relay

connector:
	npm --prefix connector run build

check-host:
	go -C host vet ./...
	go -C host test -race ./...

check-relay:
	go -C relay vet ./...
	go -C relay test -race ./...

check-connector: connector
	go -C connector/compress vet ./...
	go -C connector/compress test -race ./...
	node --test connector/test.mjs connector/transport.test.mjs

fixture:
	go -C host test -c -trimpath -o ../bin/fixture-host ./internal/gateway

contract: all fixture
	node --test bench/contract.test.mjs

check: check-host check-relay check-connector contract

bench: all fixture
	node bench/run.mjs

bench-link: all fixture
	node bench/bandwidth.mjs

bench-codecs: all fixture
	node bench/codecs.mjs

bench-usage: all fixture
	node bench/usage.mjs

bench-levels:
	go -C connector/compress test -run '^$$' -bench '^BenchmarkZstdLevels$$' -benchtime=15x

check-web: all fixture
	node bench/openchamber.mjs
