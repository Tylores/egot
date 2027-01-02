.PHONY: build-server build-client run-server test test-unit test-integration \
	uv-sync test-python test-webui-browser lint-python fetch-ieee-schemas validate-xsd \
	ssl-refresh help

BIN_DIR      := ./bin
UV           ?= $(or $(EGOT_UV_BIN),uv)
EGOT_ADDR    ?= localhost:8443
EGOT_UI_ADDR ?= 127.0.0.1:8080
EGOT_DB      ?= data/egot.db
EGOT_SSL     ?= ./ssl

# ─── Server & Client Build / Run ──────────────────────────────────────────────

build-server:
	@echo "Building egot-server..."
	@mkdir -p $(BIN_DIR)
	@go build -o $(BIN_DIR)/egot-server ./cmd/egot-server

build-client:
	@echo "Building egot-client..."
	@mkdir -p $(BIN_DIR)
	@go build -o $(BIN_DIR)/egot-client ./cmd/egot-client

run-server: build-server build-client
	@if [ "$$(ulimit -n)" -lt 65536 ] 2>/dev/null; then \
		echo "Note: ulimit -n is $$(ulimit -n). For >1,000 distinct mTLS clients, run 'ulimit -n 65536' and widen net.ipv4.ip_local_port_range."; \
	fi
	@$(BIN_DIR)/egot-server -addr $(EGOT_ADDR) -ui-addr "$(EGOT_UI_ADDR)" -db $(EGOT_DB) -ssl $(EGOT_SSL)

# ─── Go Tests ─────────────────────────────────────────────────────────────────

test:
	@echo "Running all Go tests..."
	@go test -race ./...

test-unit:
	@echo "Running Go unit tests..."
	@go test -short ./...

test-integration:
	@echo "Running Go integration tests..."
	@go test -v ./test/integration/... ./internal/egotserver/...

# ─── Python (uv) & IEEE 2030.5-2023 Schema Validation ─────────────────────────

uv-sync:
	@$(UV) sync

test-webui-browser:
	@$(UV) run --group browser pytest -v -s scripts/test_webui_browser.py

test-python:
	@$(UV) run pytest

lint-python:
	@$(UV) run ruff check scripts/

fetch-ieee-schemas:
	@$(UV) run python scripts/fetch_ieee_schemas.py

validate-xsd: fetch-ieee-schemas
	@$(UV) run pytest -v scripts/test_xsd_validation.py

# ─── Local Development mTLS PKI ───────────────────────────────────────────────

ssl-refresh:
	@bash scripts/gen-ssl.sh refresh

# ─── Help ─────────────────────────────────────────────────────────────────────

help:
	@echo "EGoT Unified Server, Go DER Client & Workbench Commands:"
	@echo ""
	@echo "  make build-server        - Build unified single-binary mTLS server (./bin/egot-server)"
	@echo "  make build-client        - Build reusable Go IEEE 2030.5-2023 mTLS DER client (./bin/egot-client)"
	@echo "  make run-server          - Build server + client and run egot-server (EGOT_ADDR, EGOT_UI_ADDR, EGOT_DB, EGOT_SSL)"
	@echo "  make ssl-refresh         - Regenerate local CA, server, and default client mTLS certs"
	@echo ""
	@echo "Large Fleet Tuning (>1,000 distinct mTLS DER clients):"
	@echo "  ulimit -n 65536"
	@echo "  sudo sysctl -w net.ipv4.ip_local_port_range='10240 65535'"
	@echo ""
	@echo "Go Tests:"
	@echo "  make test                - Run all Go tests with race detector"
	@echo "  make test-unit           - Run fast Go unit tests (-short)"
	@echo "  make test-integration    - Run Go integration & egotserver tests"
	@echo ""
	@echo "Python (uv) & IEEE 2030.5-2023 XSD Validation:"
	@echo "  make uv-sync             - Sync Python environment from pyproject.toml / uv.lock"
	@echo "  make test-python         - Run Python pytest suite via uv"
	@echo "  make test-webui-browser  - Run headless Workbench regressions (requires Chromium)"
	@echo "  make lint-python         - Lint scripts/ with ruff via uv"
	@echo "  make fetch-ieee-schemas  - Download IEEE 2030.5-2023 sep.xsd & sep_wadl.xml into .cache/"
	@echo "  make validate-xsd        - Fetch IEEE 2030.5-2023 schemas and run CGO-free lxml XSD tests"
	@echo "  make help                - Show this help message"
