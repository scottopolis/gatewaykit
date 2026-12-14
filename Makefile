.PHONY: test fuzz build run mock dashboard verify sim sim-selfcheck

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

# Deterministic simulation: 10,000 seeded runs each. Replay one: make sim SEED=1234
SEED ?= -1
sim:
	go test -count=1 ./internal/proxy ./internal/ratelimit -run TestSim -sim.seeds=10000 -sim.seed=$(SEED)

# Plants known bugs and requires the simulation to catch every one.
sim-selfcheck:
	scripts/sim-selfcheck.sh
