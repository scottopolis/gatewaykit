.PHONY: test fuzz build run mock dashboard verify

# The whole suite, with the race detector, in one command.
test:
	go test -race -count=1 ./...

# Run each fuzz test briefly (Go runs one fuzz target at a time).
fuzz:
	go test ./internal/config  -run '^$$' -fuzz FuzzConfig  -fuzztime 20s
	go test ./internal/gateway -run '^$$' -fuzz FuzzRouting -fuzztime 20s

build:
	go build -o bin/ ./cmd/...

run: build
	./bin/gateway gateway.yaml

mock: build
	./bin/mockupstream -ports 3001,3002,3003,3004,3005,3006

dashboard: build
	./bin/dashboard

# Formal checks: spec lock, then every TLA+ model in spec/EXPECTATIONS.
verify:
	scripts/verify-spec.sh
