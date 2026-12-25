# egot — IEEE 2030.5 (SEP 2.0) Single-Server Platform

Smart Energy Profile 2.0 (IEEE Std 2030.5) server, operator scheduler/settlement engine, and DER emulation tooling in Go for closed-loop evaluation of 6 GMLC grid services across 5 ESI lifecycle phases (`Registration → Scheduling → Operation → Verify → Settlement`).

## Unified Server (`cmd/egot-server`)

All active IEEE 2030.5 function sets and the operator scheduler/settlement engine run inside **one mTLS Go binary (`egot-server`)** backed by **one SQLite database (`data/egot.db`, WAL mode)** with zero Nginx dependency:

- **Active IEEE 2030.5 routes:**
  - `DCAP` (`/dcap`)
  - `TimeOfUse` (`/tm`)
  - `EDevice` (`/edev`, `/edev/{id1}`, `/edev/{id1}/rg`, `/edev/{id1}/lsl`, `/edev/{id1}/lel`, `/edev/{id1}/dstat`, ...)
  - `DER` & `DERP` (`/der`, `/derp`, `/derp/{id1}/dc`, `/derp/{id1}/derc`, `/derp/{id1}/actderc`, `/derp/{id1}/dderc`, ...)
  - `DR` (`/dr`, `/dr/{id1}/edc`, `/dr/{id1}/actedc`)
  - `FlowReservation` (`/frq`, `/frp`)
  - `MUP` (`/mup`, `/mup/{id1}`, `/mup/{id1}/mr`)
  - `Notify` (`/ntfy`)
  - `rsps` (`/rsps`, `/rsps/{id1}/rsp`)
  - `TariffProfile` (`/tp`, `/tp/{id1}/rc/{id2}/tti/{id3}/cti`)
  - `Bill` (`/bill`, `/bill/{id1}/ca/{id2}/actbp`, `/bill/{id1}/ca/{id2}/bp`, `/bill/{id1}/ca/{id2}/ver`)
  - `PPY` (`/ppy`, `/ppy/{id1}/ab`, `/ppy/{id1}/cr`)
- **Operator orchestration endpoints (same server, live SQLite store):**
  - `GET`/`POST /operator/clock` — reads, pins (`epoch_seconds`), advances (`advance_seconds`), or resets (`reset: true`) the server's simulated clock shared with `/tm` (`TimeOfUse`) and operator timestamps.
  - `POST /operator/schedule` — schedules live `FlowReservationRequest`s (EIM 5-min, Day-Ahead hourly, or feeder-aware with optional `topology`) and persists `FlowReservationResponse` (`/frp`) + `DERControl` (`/derp/1/derc`, `/derp/1/actderc`) records.
  - `POST /operator/dr` — reads live `LoadShedAvailability` (`/edev/{id}/lsl`) records, runs `DRScheduler` / `FeederAwareDispatcher.ScheduleDR` (with optional `topology`), and persists `EndDeviceControl` (`/dr/1/edc`, `/dr/1/actedc`) records for Blackstart cold-load pickup and Reserve dispatch.
  - `POST /operator/settlement` — reconciles verified `MUP` telemetry (interpreting IEEE 2030.5 `ReadingType.FlowDirection` and `Uom`) against scheduled `DERControl` commitments using the active `TariffProfile` rate and writes settled credit records to `Bill` (`/bill/.../actbp`, `/bill/.../ver`) and `PPY` (`/ppy/.../ab`, `/ppy/.../cr`).
- **Excluded from `egot-server`:** `File`, `BRS`, `SDevice`, and separate `DERP` services.
- **Transport security:** Standard TLS 1.2+ mTLS directly on `egot-server` (peer certificates read directly from `r.TLS.PeerCertificates`, compatible with standard Go/Python TLS clients).

### Quick Start

1. **Generate local mTLS certificates** (requires `openssl`):
   ```shell
   make ssl-refresh
   make ssl-clients N=5   # ssl/client-0001.crt ... ssl/client-0005.crt
   ```
   `scripts/gen-ssl.sh` issues `ssl/server.crt` with SANs `DNS:egot.internal.com,DNS:localhost,IP:127.0.0.1` so Python clients connecting to `https://localhost:8443` verify the server certificate cleanly.

2. **Build and run `egot-server` (mTLS protocol + embedded Workbench Web UI):**
   ```shell
   make build-server
   make run-server
   # Starts:
   #   mTLS IEEE 2030.5 server:  https://localhost:8443
   #   Local HTTP Workbench UI:  http://127.0.0.1:8080/ui/
   #
   # Optional overrides (pass EGOT_UI_ADDR="" or -ui-addr "" to disable the UI):
   # make run-server EGOT_ADDR=localhost:8443 EGOT_UI_ADDR=127.0.0.1:8080 EGOT_DB=data/egot.db EGOT_SSL=./ssl
   ```

3. **Run tests:**
   ```shell
   go vet ./...
   go test -race ./...
   python3 -m py_compile scripts/egot_sim.py scripts/export_feeder_graph.py scripts/gen_topology.py scripts/test_egot_sim_live.py
   python3 -m unittest -v scripts/test_egot_sim_live.py
   ```

## Embedded Workbench Web UI (`internal/webui`)

`egot-server` embeds a zero-build Go `html/template` + vendored HTMX + HTML5 `<canvas>` workbench on `-ui-addr` (default `127.0.0.1:8080`), strictly separated from the mTLS-only IEEE 2030.5 listener on `-addr` (`localhost:8443`):

- **`/ui/feeders` — Network & Feeder Manager:**
  - Select local feeders (`model/IEEE13Nodeckt.dss` or downloaded `feeders/**/Master.dss`), overlay solved per-unit (`pu`) bus voltages from any saved run, pan/zoom an HTML5 `<canvas>` topology graph (1,000–5,000+ SMART-DS buses with spatial hit-testing and primary/secondary filtering), and click any bus to place or move a DER before running.
  - Browse `s3://oedi-data-lake/SMART-DS/v1.0/` over unsigned HTTPS (`2016/`, `2017/`, `2018/` → region → subregion → `scenarios/base_timeseries/opendss/` → feeder), read the cached `SMART-DS/v1.0/User_Guide/Readme.md` model selection guide, and download individual feeder prefixes (+ required parent `Master.dss`, `Buscoords.dss`, `LoadShapes.dss`) into gitignored `feeders/<region>/<subregion>/<feeder>/`.
- **`/ui/ders` — DER Fleet & Schedules:**
  - Edit the active DER topology JSON (`bus`, `kv` defaulting to `0.24`, `phases`, `der_type`, `rated_kw`/`rated_kvar`, custom `[[v_pu, q_pu], ...]` Volt-Var curves, and `FlowReservation` schedule windows), or mint client certs and sync canonical `LFDI` / 12-digit §6.3.3 `SFDI` identities directly into the SQLite `authorized_devices` registry.
- **`/ui/scenarios` — Scenario Builder & Run Controls:**
  - Launch or stop managed runs (`baseline`, `volt-var`, `eim`, `day-ahead`, `reserve`, `blackstart`) with seeded presets (`config/scenarios/*.json`), `--mock-dss` toggle, **pre-run clean-slate DB reset** (clears operational `kv`, resets `SimClock`, preserves `authorized_devices`, and re-seeds `TariffProfile`), and live SSE step/log streaming into `data/runs/<runID>/`.
- **`/ui/traffic` — Protocol Traffic & Latency Inspector:**
  - Bounded 2,000-entry ring buffer capturing **metadata and allowlisted HTTP headers only** (timestamp, method, path, status, latency `ms`, wire byte counts, peer `LFDI`/`SFDI`, inferred ESI phase, and `Content-Type`/`Accept`/`Location`/`User-Agent` — XML/JSON bodies are never buffered or logged).
- **`/ui/runs` & `/ui/runs/{runID}` — Measurements, Verification & Settlement:**
  - Time-series voltage envelope, feeder losses, scheduled vs. `MUP`-verified `kWh`/`kvarh`, per-DER compliance & `TariffProfile` → `Bill` → `PPY` credit ledger, and CSV/JSON exports.
- **`/ui/compare` — Baseline vs. Grid Service Comparison:**
  - Side-by-side KPI deltas (voltage envelope & ANSI `[0.95, 1.05]` excursion steps, peak/mean loss reduction `kW`/`%`, compliance ratio, HTTP p95 latency, settled USD credits), overlaid charts, and aligned step-by-step CSV diff export.

### End-to-End Workbench Workflow (SMART-DS Feeder + Baseline vs. Service Pair)

1. **Start `egot-server` with the Workbench UI:**
   ```shell
   make ssl-refresh && make ssl-clients N=5
   ./bin/egot-server -addr localhost:8443 -ui-addr 127.0.0.1:8080 -db data/egot.db -ssl ./ssl
   ```
   Open `http://127.0.0.1:8080/ui/` locally.

2. **Browse & Download a SMART-DS Feeder (Optional):**
   - Navigate to **Network & Feeders** (`/ui/feeders`) → click **Model Selection Guide (Readme.md)** or **Browse OEDI S3**.
   - Drill down (e.g., `2018/` → `AUS/` → `P1R/` → `scenarios/` → `base_timeseries/` → `opendss/` → `p1rhs0_1247/` → `p1rhs0_1247--p1rdt5663/`) and click **Download Feeder**.
   - Once completed, select the feeder in the top dropdown, filter to **Secondary Only (≤ 0.65 kV)** on the Canvas, and click buses to assign DERs at `0.24 kV`.

3. **Run a Baseline + Grid Service Pair (UI or CLI):**
   - **In the UI (`/ui/scenarios`):** Click the **Baseline (Zero DER Dispatch, 12x5m)** preset → ensure **Clean-slate DB reset before run** is checked → click **Start Live mTLS Run**. After completion, select **Voltage Management — Closed-Loop Volt-Var (12x5m)** (or **EIM**) and click **Start Live mTLS Run**.
   - **Or via CLI into distinct run folders:**
     ```shell
     python3 scripts/egot_sim.py --mode live --dss model/IEEE13Nodeckt.dss \
       --server https://localhost:8443 --ca ssl/ca.crt --topology config/der_topology.json \
       --scenario baseline --step-seconds 300 --steps 12 --workers 5 --out-dir data/runs/manual-baseline

     python3 scripts/egot_sim.py --mode live --dss model/IEEE13Nodeckt.dss \
       --server https://localhost:8443 --ca ssl/ca.crt --topology config/der_topology.json \
       --scenario volt-var --step-seconds 300 --steps 12 --workers 5 --out-dir data/runs/manual-volt-var
     ```

4. **Compare Baseline vs. Grid Service:**
   - Open **Baseline Comparison** (`/ui/compare`), select Run A (`baseline`) and Run B (`volt-var`), inspect voltage excursion and feeder loss reductions alongside settled `Bill`/`PPY` credits, and click **Export Aligned Diff CSV**.

### Host Entry (Optional)

For local TLS hostname matching if using `egot.internal.com`:

```shell
127.0.0.1   egot.internal.com
```

### Go Package Usage

Import the self-contained SEP 2.0 models and canonical IEEE 2030.5 §6.3.3 LFDI/SFDI helpers:

```go
import "github.com/Tylores/egot/sep"
```

## Grid Service Lifecycles

The 6 GMLC common grid services are documented across all 5 ESI phases in `lifecycles/`:

- `lifecycles/energy_scheduling.md` (Day-Ahead hourly `FlowReservation`)
- `lifecycles/regulation.md` (5-min EIM `FlowReservation`)
- `lifecycles/reserve.md` (`FlowReservation` + `EDevice` `/lsl`)
- `lifecycles/blackstart.md` (DR `EndDeviceControl` cold-load pickup + DERP Frequency-Watt)
- `lifecycles/frequency_response.md` (`DER`/`DERP` Frequency-Watt — readable/configurable via `DER`/`DERCurve` routes; transient dynamics are out of scope for OpenDSS steady-state simulation)
- `lifecycles/voltage_management.md` (`DER`/`DERP` Volt-Var `CurveType=11` — closed-loop in OpenDSS)

## OpenDSS Live Co-Simulation (`scripts/egot_sim.py`)

`scripts/egot_sim.py` couples OpenDSS (`model/IEEE13Nodeckt.dss` or any OEDISI / SMART-DS circuit) to `egot-server` over live, concurrent, per-DER mTLS across all 5 ESI lifecycle phases (`Registration → Scheduling → Operation → Verify → Settlement`), plus `--scenario baseline` for zero-dispatch reference runs (`scripts/export_feeder_graph.py` extracts feeder buses, coordinates, secondary flags, branches, and solved `pu` voltages to JSON).

### 1. Generate Client Certs and Feeder-Agnostic Topology JSON

```shell
make ssl-refresh
make ssl-clients N=5

python3 scripts/gen_topology.py \
  --ssl-dir ssl \
  --feeder IEEE13Nodeckt \
  --default-kv 0.24 \
  --buses 671,632,680 \
  --capacity-kw 50 \
  --output config/der_topology.json
```

See [config/der_topology.example.json](config/der_topology.example.json) for the schema (`feeder`, `default_kv`, `node_capacities`, `ders` with `bus`, `kv`, `phases`, `cert`, `key`, `lfdi`, and 12-digit §6.3.3 `sfdi`).

> **Swapping in OEDISI / SMART-DS Feeders & Secondary Base Voltage (`0.24 kV`):**
> No IEEE 13-node bus name (`671`) is hardcoded in live mode — point `--dss` at your OEDISI / SMART-DS master `.dss` file and pass a matching `--topology` JSON mapping DERs to secondary bus names. `default_kv` defaults to `0.24` kV (standard secondary) and is never silently overridden to `2.4` kV. On primary-only models such as `model/IEEE13Nodeckt.dss` where bus `671` operates at 4.16 kV L-L (2.4 kV L-N), either attach DERs to secondary buses behind a service transformer or explicitly set per-DER `kv` in your topology JSON.

### 2. Start `egot-server`

```shell
make run-server
```

### 3. Run Concurrent Live mTLS Co-Simulation

```shell
# 5-minute EIM (alternating injection / load absorption across steps)
python3 scripts/egot_sim.py \
  --mode live \
  --dss model/IEEE13Nodeckt.dss \
  --server https://localhost:8443 \
  --ca ssl/ca.crt \
  --topology config/der_topology.json \
  --scenario eim \
  --step-seconds 300 \
  --steps 12 \
  --workers 5 \
  --out-dir data/runs

# Closed-loop Volt-Var (CurveType=11: AllBusMagPu -> local curve eval -> kvar -> Solve -> MUP)
python3 scripts/egot_sim.py \
  --mode live \
  --dss model/IEEE13Nodeckt.dss \
  --server https://localhost:8443 \
  --ca ssl/ca.crt \
  --topology config/der_topology.json \
  --scenario volt-var \
  --step-seconds 300 \
  --steps 12 \
  --workers 5 \
  --out-dir data/runs

# Other scenarios: day-ahead (--step-seconds 3600), blackstart, reserve
# Use --workers 1 for deterministic debugging, or --mock-dss to smoke-test without opendssdirect.
```

Each live run exports step-level metrics (bus min/avg/max `pu`, losses `kW`, scheduled vs. `MUP`-verified `kWh`/`kvarh`, settled `Bill`/`PPY` credit, and per-step HTTP status counts + p50/p95 latency) to `<out-dir>/<scenario>_steps.csv` and `<out-dir>/<scenario>_summary.json`.

### Offline CSV Replay (Backward Compatible)

```shell
python3 scripts/egot_sim.py --mode offline --dss model/IEEE13Nodeckt.dss
```

### IEEE 2030.5 `FlowDirection` Sign Conventions

| Service Mode | IEEE 2030.5 `MUP` (`ReadingType` + `Reading.value`) | `internal/operator` | OpenDSS `Generator` |
|---|---|---|---|
| Injection / Generation | `FlowDirection=19` (Reverse), `value >= 0`, `Uom=72` (Wh) | `+kW` / `+kWh` | `kW > 0` |
| Load / Charging / Absorption | `FlowDirection=1` (Forward), `value >= 0`, `Uom=72` (Wh) | `-kW` / `-kWh` | `kW < 0` |
| Reactive Injection / Absorption | `FlowDirection=19` / `1`, `value >= 0`, `Uom=73` (varh) | `+kvar` / `-kvar` | `kvar > 0` / `< 0` |
| Bus Voltage | `FlowDirection=0` (N/A), `value = V`, `Uom=29` (V) | Ignored for `kWh` | `AllBusMagPu * kV * 1000` |

## Documentation

| Topic | Location |
|-------|----------|
| Historical microservices layout | [docs/development/microservices.md](docs/development/microservices.md) |
| HTTP handlers (patterns, WADL compliance) | [docs/development/handlers.md](docs/development/handlers.md) |
| Testing | [docs/testing/README.md](docs/testing/README.md) |
| Testing quick reference | [docs/testing/quick-reference.md](docs/testing/quick-reference.md) |
| Route testing | [docs/testing/routing.md](docs/testing/routing.md) |
| CI/CD integration | [docs/testing/ci-cd.md](docs/testing/ci-cd.md) |
| Scaffold generator | [docs/tools/scaffold-gen.md](docs/tools/scaffold-gen.md) |
| WADL extractor | [cmd/wadl-extract/README.md](cmd/wadl-extract/README.md) |
| SEP 2 resource paths | [wadl/RESOURCE_URI_PATHS.md](wadl/RESOURCE_URI_PATHS.md) |
