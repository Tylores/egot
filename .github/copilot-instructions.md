# Copilot Instructions

## Build, test, and lint commands

- Build everything: `go build ./...`
- Build the unified server binary: `make build-server` (outputs `./bin/egot-server`)
- Run the unified mTLS server + local Workbench UI: `make run-server` (`EGOT_ADDR=localhost:8443`, `EGOT_UI_ADDR=127.0.0.1:8080`, `EGOT_DB=data/egot.db`, `EGOT_SSL=./ssl`)
- Run all Go tests (with race detector): `make test` or `go test -race ./...`
- Run fast Go unit tests: `make test-unit`
- Run Go integration tests: `make test-integration`
- Run Go static checks: `go vet ./...`
- Sync the `uv` Python environment: `make uv-sync` (`uv sync`)
- Run Python tests (`pytest`): `make test-python` (`uv run pytest`)
- Lint Python scripts (`ruff`): `make lint-python` (`uv run ruff check scripts/`)
- Download IEEE 2030.5-2023 schemas on demand (gitignored `.cache/ieee-2030.5/`): `make fetch-ieee-schemas`
- Validate EGoT XML payloads against IEEE 2030.5-2023 `sep.xsd` (CGO-free `lxml`): `make validate-xsd`
- Regenerate local mTLS certificates: `make ssl-refresh` (and `bash scripts/gen-ssl.sh clients <N>` for numbered DER certs)
- Show available targets: `make help`

## High-level architecture

- **Single-binary Go server (`cmd/egot-server`):** All active IEEE 2030.5 (SEP 2.0) function sets (`DCAP`, `TimeOfUse`, `EDevice`, `DER`/`DERP`, `DR`, `FlowReservation`, `MUP`, `Notify`, `rsps`, `TariffProfile`, `Bill`, `PPY`) and operator orchestration endpoints (`/operator/clock`, `/operator/schedule`, `/operator/dr`, `/operator/settlement`) are wired onto one `http.ServeMux` in `internal/egotserver/server.go`.
- **Unified SQLite persistence (`internal/store` + `internal/registry`):** All handlers, the operator engine, and authorized device identities share one pure-Go SQLite database (`modernc.org/sqlite`, WAL mode, zero CGO).
- **Direct TLS 1.2+ mTLS (`internal/tlsutil`):** `egot-server` terminates mTLS directly using `tlsutil.NewServerConfig(sslDir)` and reads client peer certificates from `r.TLS.PeerCertificates` (no reverse proxy or forwarded cert headers).
- **Self-contained SEP 2.0 XML models (`sep/`):** `sep/sep.go` holds the XML types and `sep/utils.go` provides canonical IEEE 2030.5 §6.3.3 LFDI and 12-digit check-digit SFDI derivation.
- **Route registry (`internal/routes/routes.go`):** Defines `DefaultServerAddr` (`localhost:8443`, overridable via `-addr` or `EGOT_ADDR`) and the active SEP 2.0 + operator path table.
- **Operator & simulated clock (`internal/operator`, `internal/simclock`):** Thread-safe simulated clock shared with `/tm`, EIM/Day-Ahead `FlowReservation` scheduling, feeder-aware DR dispatch (`/edev/{id}/lsl` → `EndDeviceControl`), and `FlowDirection`/`Uom`-aware `MUP` verification and `TariffProfile` → `Bill` → `PPY` settlement.
- **Embedded Workbench Web UI (`internal/webui`):** Zero-build Go `html/template` + vendored HTMX + HTML5 `<canvas>` workbench served on a separate loopback HTTP listener (`-ui-addr 127.0.0.1:8080`, disabled with `-ui-addr ""`). Includes SMART-DS OEDI S3 feeder browsing/downloading, DER & house DHW configuration with 24h Option B disaggregation previews, managed live simulation runs, metadata-only protocol traffic inspection, privacy reports, and Baseline vs. Grid Service comparison + LaTeX figure export.
- **Python co-simulation & analysis stack (`pyproject.toml`, `uv.lock`, `scripts/`):** Managed strictly via `uv` (`uv run python ...`). Couples OpenDSS (`opendssdirect.py`), physics-based DER models (`scripts/der_models.py`), house-level stochastic DHW/appliance coupling via `Tylores/dhw-event-gen` (`scripts/dhw_coupling.py`), live concurrent per-DER mTLS simulation (`scripts/egot_sim.py`), ESI privacy post-processing (`scripts/analyze_privacy.py`), 300-DPI PNG + vector EPS LaTeX plots (`scripts/generate_dissertation_plots.py`), and on-demand IEEE 2030.5-2023 XSD validation (`scripts/fetch_ieee_schemas.py`, `scripts/test_xsd_validation.py`).

## Key conventions

- **Zero CGO in Go:** Keep `go.mod` free of CGO dependencies (`modernc.org/sqlite` only); run XSD schema validation through `uv` + `lxml` rather than CGO libxml bindings.
- **`uv`-only Python invocations:** Invoke all Python scripts from Go (`internal/webui`) and Make via `uv run python <script>` (honoring `EGOT_UV_BIN`).
- **Path parameters & handler conventions:** SEP 2.0 routes use Go 1.22+ ServeMux numbered placeholders (`{id1}`, `{id2}`, ...) parsed via `req.PathValue(...)`. Handlers authenticate peer certificates via `r.TLS.PeerCertificates`, validate numeric IDs, set `Content-Type: application/sep+xml` before writing status headers, and encode SEP XML responses.
- **Non-destructive OpenDSS disaggregation:** Never mutate source OpenDSS `.dss` or SMART-DS `.csv` load-shape files under `model/` or `feeders/`; apply Option B base-load subtraction in memory at runtime.
- **Git hygiene:** Never commit SQLite runtime files (`*.db*`), `.cache/` IEEE copyrighted schemas, `.venv/`, `bin/`, root binaries (`emulator-der`), downloaded `feeders/`, or runtime `data/runs/` artifacts.
