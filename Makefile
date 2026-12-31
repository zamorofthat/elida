.PHONY: build model test-model run stop restart run-policy run-demo test clean docker check hooks test-replay live-suite

# Build variables
BINARY_NAME=elida
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
BUILD_TIME=$(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
LDFLAGS=-ldflags "-X main.Version=${VERSION} -X main.buildTime=${BUILD_TIME}"

# Build the binary
build:
	go build ${LDFLAGS} -o bin/${BINARY_NAME} ./cmd/elida

# Injection model artifact (see scripts/models/README.md).
#
# scripts/models/pins.env is the single source of the model pins.
# DEFENDER_COMMIT defaults to its PINNED_DEFENDER_COMMIT, the only value
# fetch.sh accepts, so it never floats. The Python versions are the ones
# build.sh enforces: another version may serialize a different graph and
# change the model.onnx digest.
include scripts/models/pins.env
DEFENDER_COMMIT ?= $(PINNED_DEFENDER_COMMIT)
MODEL_DIR = models/injection
MODEL_INT8_DIR = build/model-int8
MODEL_VENV = build/model-venv
MODEL_INPUTS = $(shell find scripts/models -type f -not -name '*.pyc') docs/model-card-injection.md

# Build the float32 model artifact into models/injection/ (gitignored, ~90 MiB).
# Idempotent: rebuilds only when scripts/models/ or the model card is newer
# than the built manifest.
model: $(MODEL_DIR)/manifest.json

$(MODEL_DIR)/manifest.json: $(MODEL_INPUTS) | $(MODEL_VENV)/.installed
	@test -n "$(DEFENDER_COMMIT)" || (echo "set DEFENDER_COMMIT=<upstream sha>; see scripts/models/README.md" && exit 1)
	PYTHON="$(CURDIR)/$(MODEL_VENV)/bin/python3" DEFENDER_COMMIT=$(DEFENDER_COMMIT) scripts/models/build.sh

$(MODEL_VENV)/.installed:
	python3 -m venv $(MODEL_VENV)
	$(MODEL_VENV)/bin/pip install --quiet 'onnx==1.23.1' 'numpy==2.5.3'
	@touch $@

# Run the model-backed tests, including the conversion parity gate, against
# models/injection/ and the int8 parity directory build.sh leaves in
# build/model-int8/. No -race: GoMLX aborts under checkptr, so plain -race
# skips the real-model tests (add -race -gcflags=all=-d=checkptr=0 to run
# them under the race detector, at several minutes of link time).
test-model: model
	ELIDA_TEST_MODEL_PATH="$(CURDIR)/$(MODEL_DIR)" \
	ELIDA_TEST_INT8_MODEL_PATH="$(CURDIR)/$(MODEL_INT8_DIR)" \
	  go test -count=1 ./internal/decision/...
	ELIDA_TEST_MODEL_PATH="$(CURDIR)/$(MODEL_DIR)" \
	ELIDA_TEST_INT8_MODEL_PATH="$(CURDIR)/$(MODEL_INT8_DIR)" \
	  go test -count=1 -v ./test/unit/ -run 'TestRealModel|TestEmbedded|TestModelParity'

# Run locally
run: build
	./bin/${BINARY_NAME} -config configs/elida.yaml

# Run with hot reload (requires air: go install github.com/cosmtrek/air@latest)
dev:
	air

# Stop running ELIDA server
stop:
	@pkill -f "bin/${BINARY_NAME}" 2>/dev/null || echo "ELIDA not running"

# Restart ELIDA server
restart: stop build
	@sleep 0.5
	./bin/${BINARY_NAME} -config configs/elida.yaml

# Run with policy engine enabled
run-policy: build
	ELIDA_POLICY_ENABLED=true ELIDA_POLICY_PRESET=standard ./bin/${BINARY_NAME} -config configs/elida.yaml

# Run the README walkthrough against a local model stub, without cached results.
.PHONY: demo-session
demo-session:
	@go test -count=1 -v -run '^TestSessionDemo$$' ./cmd/elida

# Run with policy + storage + capture-all (demo mode)
run-demo: build
	ELIDA_POLICY_ENABLED=true ELIDA_POLICY_PRESET=standard ELIDA_STORAGE_ENABLED=true ELIDA_STORAGE_CAPTURE_MODE=all ./bin/${BINARY_NAME} -config configs/elida.yaml

# Run unit tests (no external dependencies)
test:
	go test -v ./test/unit/...

.PHONY: bench-mcp-read
bench-mcp-read:
	@set -eu; \
	dir=$$(mktemp -d); \
	trap 'rm -f "$$dir/peer"; rmdir "$$dir"' EXIT; \
	go test -c -o "$$dir/peer" ./test/integration; \
	chmod 0500 "$$dir/peer"; \
	go test -run '^$$' -bench '^BenchmarkMCPRead$$' -benchtime=100x ./internal/toolrunner -args -mcp-peer="$$dir/peer"

# Run integration tests (requires Redis)
test-integration: redis-up
	go test -v ./test/integration/...

# Replay Claude Code and OpenCode traffic through the elida binary (no Redis,
# no API keys; about 40 seconds while sessions time out)
test-replay:
	go test -v -count=1 -run TestReplay ./test/integration/...

# Live Claude Code and OpenCode runs through a running ELIDA (manual check;
# see the script's header for prerequisites)
live-suite:
	./scripts/live-suite.sh

# Run all tests
test-all: redis-up
	go test -v ./test/...

# Run tests with coverage
test-coverage:
	go test -coverprofile=coverage.out ./test/unit/...
	go tool cover -html=coverage.out -o coverage.html

# Run all tests with coverage
test-coverage-all: redis-up
	go test -coverprofile=coverage.out ./test/...
	go tool cover -html=coverage.out -o coverage.html

# Clean build artifacts
clean:
	rm -rf bin/
	rm -f coverage.out coverage.html

# Format code
fmt:
	go fmt ./...

# Lint code (requires golangci-lint)
lint:
	golangci-lint run

# Compile check: every package and every test binary must build (no test
# runs). This is what the commit gate runs.
check:
	go build ./...
	go test -count=1 -run '^$$' ./... >/dev/null

# Install the compile check into this clone's pre-commit and pre-merge-commit
# hooks (chained after any existing hook; shared by all worktrees of the clone)
hooks:
	@sh scripts/githooks/install

# Download dependencies
deps:
	go mod download
	go mod tidy

# Build Docker image
docker:
	docker build --build-arg DEFENDER_COMMIT=$(DEFENDER_COMMIT) -t elida:${VERSION} .
	docker tag elida:${VERSION} elida:latest

# Push Docker image to Docker Hub
docker-push:
	./scripts/docker-push.sh ${VERSION} --latest

# Push Docker image with specific version
docker-push-version:
	./scripts/docker-push.sh ${VERSION}

# Run in Docker
docker-run:
	docker run -p 8080:8080 -p 9090:9090 elida:latest

# Quick test against Ollama
test-ollama:
	@echo "Testing against Ollama..."
	curl -s http://localhost:8080/api/tags | jq .

# Test streaming
test-stream:
	@echo "Testing streaming..."
	curl -s http://localhost:8080/api/generate \
		-d '{"model": "qwen:0.5b", "prompt": "Hello", "stream": true}'

# Check active sessions
sessions:
	curl -s http://localhost:9090/control/sessions | jq .

# Check stats
stats:
	curl -s http://localhost:9090/control/stats | jq .

# Health check
health:
	curl -s http://localhost:9090/control/health | jq .

# Start Redis container
redis-up:
	docker compose up -d redis

# Stop Redis container
redis-down:
	docker compose down

# Run with Redis backend
run-redis: build redis-up
	ELIDA_SESSION_STORE=redis ./bin/${BINARY_NAME} -config configs/elida.yaml

# Start full stack (Redis + ELIDA)
up:
	docker compose up -d

# Stop full stack
down:
	docker compose down

# View Redis keys
redis-keys:
	docker compose exec redis redis-cli KEYS "elida:*"

# Flush Redis
redis-flush:
	docker compose exec redis redis-cli FLUSHDB

# Start Jaeger for tracing
jaeger-up:
	docker compose up -d jaeger

# Run with telemetry (stdout exporter for debugging)
run-telemetry: build
	ELIDA_TELEMETRY_ENABLED=true ELIDA_TELEMETRY_EXPORTER=stdout ./bin/${BINARY_NAME} -config configs/elida.yaml

# Run with Jaeger tracing
run-jaeger: build jaeger-up
	ELIDA_TELEMETRY_ENABLED=true ELIDA_TELEMETRY_EXPORTER=otlp ELIDA_TELEMETRY_ENDPOINT=localhost:4317 ./bin/${BINARY_NAME} -config configs/elida.yaml

# Open Jaeger UI
jaeger-ui:
	open http://localhost:16686

# Run with SQLite storage enabled (capture-all mode)
run-storage: build
	ELIDA_STORAGE_ENABLED=true ELIDA_STORAGE_PATH=data/elida.db ELIDA_STORAGE_CAPTURE_MODE=all ./bin/${BINARY_NAME} -config configs/elida.yaml

# Run with all features (storage + telemetry + capture-all)
run-full: build jaeger-up
	ELIDA_STORAGE_ENABLED=true ELIDA_STORAGE_PATH=data/elida.db ELIDA_STORAGE_CAPTURE_MODE=all ELIDA_TELEMETRY_ENABLED=true ELIDA_TELEMETRY_EXPORTER=otlp ELIDA_TELEMETRY_ENDPOINT=localhost:4317 ./bin/${BINARY_NAME} -config configs/elida.yaml

# Run with WebSocket support enabled
run-websocket: build
	ELIDA_WEBSOCKET_ENABLED=true ./bin/${BINARY_NAME} -config configs/elida.yaml

# Run with WebSocket + policy (for voice AI agents)
run-websocket-policy: build
	ELIDA_WEBSOCKET_ENABLED=true ELIDA_POLICY_ENABLED=true ELIDA_POLICY_PRESET=standard ./bin/${BINARY_NAME} -config configs/elida.yaml

# Run mock voice server for testing (simulates OpenAI Realtime API)
mock-voice:
	@which node > /dev/null || (echo "Node.js required. Install from https://nodejs.org" && exit 1)
	@test -f node_modules/ws/index.js || npm install ws
	node scripts/mock_voice_server.js

# Run ELIDA with mock voice server as backend
run-websocket-mock: build
	@echo "Starting mock voice server in background..."
	@which node > /dev/null || (echo "Node.js required" && exit 1)
	@test -f node_modules/ws/index.js || npm install ws
	@node scripts/mock_voice_server.js &
	@sleep 1
	ELIDA_WEBSOCKET_ENABLED=true ELIDA_BACKEND=ws://localhost:11434 ./bin/${BINARY_NAME} -config configs/elida.yaml

# List voice sessions
voice-sessions:
	curl -s http://localhost:9090/control/voice | jq .

# Query session history
history:
	curl -s http://localhost:9090/control/history | jq .

# Query historical stats
history-stats:
	curl -s http://localhost:9090/control/history/stats | jq .

# Query time series data
history-timeseries:
	curl -s http://localhost:9090/control/history/timeseries | jq .

# Install ELIDA as system service (auto-start on boot)
install: build
	./scripts/dev-service.sh install

# Uninstall ELIDA service
uninstall:
	./scripts/dev-service.sh uninstall

# Check service status
service-status:
	./scripts/dev-service.sh status

# Setup environment variables for AI tools
setup-env:
	./scripts/dev-service.sh env

# Web Dashboard (using bun for faster builds)
web-install:
	@which bun > /dev/null || (echo "Bun required. Install from https://bun.sh" && exit 1)
	cd web && bun install

web-build: web-install
	cd web && bun run build

web-dev:
	@which bun > /dev/null || (echo "Bun required. Install from https://bun.sh" && exit 1)
	cd web && bun run dev
