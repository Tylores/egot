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
- **Loopback operator API** (default `http://127.0.0.1:8080`, shared with the Workbench)
  - `GET`/`POST /operator/clock` — reads, pins (`epoch_seconds`), advances (`advance_seconds`), or resets (`reset: true`) the server's simulated clock shared with `/tm` (`TimeOfUse`) and operator timestamps.
  - `POST /operator/schedule` — schedules live `FlowReservationRequest`s (EIM 5-min, Day-Ahead hourly, or feeder-aware with optional `topology`) and persists `FlowReservationResponse` (`/frp`) + `DERControl` (`/derp/1/derc`, `/derp/1/actderc`) records.
  - `POST /operator/dr` — reads live `LoadShedAvailability` (`/edev/{id}/lsl`) records, runs `DRScheduler` / `FeederAwareDispatcher.ScheduleDR` (with optional `topology`), and persists `EndDeviceControl` (`/dr/1/edc`, `/dr/1/actedc`) records for Blackstart cold-load pickup and Reserve dispatch.
  - `POST /operator/settlement` — reconciles verified `MUP` telemetry (interpreting IEEE 2030.5 `ReadingType.FlowDirection` and `Uom`) against scheduled `DERControl` commitments using the active `TariffProfile` rate and writes settled credit records to `Bill` (`/bill/.../actbp`, `/bill/.../ver`) and `PPY` (`/ppy/.../ab`, `/ppy/.../cr`).
- **Excluded from `egot-server`:** `File`, `BRS`, `SDevice`, and separate `DERP` services.
- The SEP listener requires a verified, registered client certificate over TLS 1.2 with AEAD or TLS 1.3. Use the certificate’s unpadded decimal SFDI in device, bill and prepayment paths. SEP and operator requests have a 4 MiB body limit.
- The operator API trusts local processes and requires a loopback address. Keep it private. With `-ui-addr ""`, the API still listens on `-operator-addr` (default `127.0.0.1:8080`). Set both flags to empty strings to disable both services. When changing the local port, pass the matching URL to `scripts/egot_sim.py` with `--operator-url http://127.0.0.1:PORT`.

### Quick Start

1. **Sync the `uv` Python environment** (installs `opendssdirect.py`, `Tylores/dhw-event-gen`, `numpy`, `pandas`, `matplotlib`, `pytest`, and `ruff` from `pyproject.toml` / `uv.lock`):
   ```shell
   uv sync   # or: make uv-sync
   ```
   All Go Workbench subprocesses invoke Python strictly via `uv run python <script>` (override the binary path via `EGOT_UV_BIN=/path/to/uv` if needed).

2. **Generate local mTLS certificates** (requires `openssl`):
   ```shell
   make ssl-refresh
   bash scripts/gen-ssl.sh clients 5   # ssl/client-0001.crt ... ssl/client-0005.crt
   ```
   `scripts/gen-ssl.sh` issues `ssl/server.crt` with SANs `DNS:egot.internal.com,DNS:localhost,IP:127.0.0.1` so Python clients connecting to `https://localhost:8443` verify the server certificate cleanly.

3. **Build and run `egot-server` (mTLS protocol + embedded Workbench Web UI):**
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

4. **Run Go & Python test suites (and optional IEEE 2030.5-2023 XSD validation):**
   ```shell
   go vet ./...
   make test          # go test -race ./...
   make lint-python   # uv run ruff check scripts/
   make test-python   # uv run pytest
   make validate-xsd  # fetches IEEE 2030.5-2023 sep.xsd into gitignored .cache/ and runs lxml XSD checks
   ```

## Embedded Workbench Web UI (`internal/webui`)

`egot-server` embeds a zero-build Go `html/template` + vendored HTMX + HTML5 `<canvas>` workbench on `-ui-addr` (default `127.0.0.1:8080`), strictly separated from the mTLS-only IEEE 2030.5 listener on `-addr` (`localhost:8443`):

- **`/ui/feeders` — Network & Feeder Manager:**
  - Select local feeders (`model/IEEE13Nodeckt.dss` or downloaded `feeders/**/Master.dss`), overlay solved per-unit (`pu`) bus voltages from any saved run, pan/zoom an HTML5 `<canvas>` topology graph (1,000–5,000+ SMART-DS buses with spatial hit-testing and primary/secondary filtering), and click any bus to place or move a DER before running.
  - Browse `s3://oedi-data-lake/SMART-DS/v1.0/` over unsigned HTTPS (`2016/`, `2017/`, `2018/` → region → subregion → `scenarios/base_timeseries/opendss/` → feeder), read the cached `SMART-DS/v1.0/User_Guide/Readme.md` model selection guide, and download individual feeder prefixes (+ required parent `Master.dss`, `Buscoords.dss`, `LoadShapes.dss` **and all `LoadShapes.dss`-referenced time-series profile CSVs** into gitignored `feeders/<year>/<region>/<subregion>/profiles/<filename>`).
- **`/ui/ders` — DER Fleet, House DHW Schedules & Load Disaggregation Preview:**
  - Edit the active DER topology JSON (`bus`, `house_id`, `appliance_role`, `kv` defaulting to `0.24`, `phases`, `der_type`, `rated_kw`/`rated_kvar`, custom `[[v_pu, q_pu], ...]` Volt-Var curves, physics parameters, and `FlowReservation` schedule windows), or mint client certs and sync canonical `LFDI` / 12-digit §6.3.3 `SFDI` identities directly into the SQLite `authorized_devices` registry.
  - Configure house-level [`Tylores/dhw-event-gen`](https://github.com/Tylores/dhw-event-gen) parameters (`bedrooms`, `climate_location`, `start_day`, `tank_temp_f`, `mixed_temp_f`, `seed`, `include_dryer`, `load_name`) and click **Preview Profile** or **New Seed** (`POST /ui/api/ders/profile-preview`) to inspect a 24-hour 5-minute **Original vs. Disaggregated Base Load** highlighted chart, clamp markers, hot-water draw bars (`gal / 5-min`), and color-coded `cw` / `dw` / `dryer` cycle timeline blocks.
- **`/ui/scenarios` — Scenario Builder & Run Controls:**
  - Launch or stop managed runs (`baseline`, `volt-var`, `eim`, `day-ahead`, `reserve`, `blackstart`) with seeded presets (`config/scenarios/*.json`), `--mock-dss` toggle, **pre-run clean-slate DB reset** (clears operational `kv`, resets `SimClock`, preserves `authorized_devices`, and re-seeds `TariffProfile`), live SSE step/log streaming, and automatic post-run `traffic_stats.json` + ESI privacy report generation into `data/runs/<runID>/`.
- **`/ui/traffic` — Protocol Traffic & Latency Inspector:**
  - Bounded 2,000-entry ring buffer capturing **metadata and allowlisted HTTP headers only** (timestamp, method, path, status, latency `ms`, wire byte counts, peer `LFDI`/`SFDI`, inferred ESI phase, and `Content-Type`/`Accept`/`Location`/`User-Agent` — XML/JSON bodies are never buffered or logged).
- **`/ui/runs` & `/ui/runs/{runID}` — Measurements, Verification, Settlement & Privacy:**
  - Time-series voltage envelope, feeder losses, scheduled vs. `MUP`-verified `kWh`/`kvarh`, per-DER compliance & `TariffProfile` → `Bill` → `PPY` credit ledger, **Privacy & ESI Boundary Exposure** panel (5-phase SEP2 exposure table, $k$-anonymity crowd-blending scores, scrutiny outlier badges), and downloads for `steps.csv`, `summary.json`, `privacy_report.json`, and `privacy_table.tex`.
- **`/ui/compare` — Baseline vs. Grid Service Comparison & LaTeX Figure Export:**
  - Side-by-side KPI deltas (voltage envelope & ANSI `[0.95, 1.05]` excursion steps, peak/mean loss reduction `kW`/`%`, compliance ratio, HTTP p95 latency, settled USD credits), overlaid charts, aligned step-by-step CSV diff export, and one-click **Export LaTeX Figures (PNG + EPS)** zip bundle.

### End-to-End Workbench Workflow (SMART-DS Feeder + Baseline vs. Service Pair)

1. **Start `egot-server` with the Workbench UI:**
   ```shell
   uv sync
   make ssl-refresh && bash scripts/gen-ssl.sh clients 5
   ./bin/egot-server -addr localhost:8443 -ui-addr 127.0.0.1:8080 -db data/egot.db -ssl ./ssl
   ```

2. **Browse & Download a SMART-DS Feeder (Optional):**
   - Navigate to **Network & Feeders** (`/ui/feeders`) → click **Model Selection Guide (Readme.md)** or **Browse OEDI S3**.
   - Drill down (e.g., `2018/` → `AUS/` → `P1R/` → `scenarios/` → `base_timeseries/` → `opendss/` → `p1rhs0_1247/` → `p1rhs0_1247--p1rdt5663/`) and click **Download Feeder** (automatically downloads feeder `.dss` files plus every `profiles/*.csv` referenced inside `LoadShapes.dss`).
   - Once completed, select the feeder in the top dropdown, filter to **Secondary Only (≤ 0.65 kV)** on the Canvas, and click buses to assign DERs at `0.24 kV`.

3. **Preview House DHW & Disaggregated Base Load (UI or CLI):**
   - In **DER Fleet & Schedules** (`/ui/ders`), select a house in the **House DHW & Load Disaggregation Preview** panel, map `load_name` to an OpenDSS residential `Load.<load_name>`, and click **Preview Profile** (or **New Seed**).
   - Or generate the 24-hour preview JSON via CLI:
     ```shell
     uv run python scripts/preview_house_profile.py \
       --dss model/IEEE13Nodeckt.dss \
       --topology config/der_topology.example.json \
       --house-id house_671 \
       --step-seconds 300 --steps 288
     ```

4. **Run a Baseline + Grid Service Pair (UI or CLI):**
   - **In the UI (`/ui/scenarios`):** Click the **Baseline (Zero DER Dispatch, 12x5m)** preset → ensure **Clean-slate DB reset before run** is checked → click **Start Live mTLS Run**. After completion, select **Voltage Management — Closed-Loop Volt-Var (12x5m)** (or **EIM**) and click **Start Live mTLS Run**.
   - **Or via CLI into distinct run folders:**
     ```shell
     uv run python scripts/egot_sim.py --mode live --dss model/IEEE13Nodeckt.dss \
       --server https://localhost:8443 --ca ssl/ca.crt --topology config/der_topology.json \
       --scenario baseline --step-seconds 300 --steps 12 --workers 5 --out-dir data/runs/manual-baseline

     uv run python scripts/egot_sim.py --mode live --dss model/IEEE13Nodeckt.dss \
       --server https://localhost:8443 --ca ssl/ca.crt --topology config/der_topology.json \
       --scenario volt-var --step-seconds 300 --steps 12 --workers 5 --out-dir data/runs/manual-volt-var
     ```

5. **Compare Baseline vs. Grid Service & Export LaTeX Figures:**
   - Open **Baseline Comparison** (`/ui/compare`), select Run A (`baseline`) and Run B (`volt-var`), and click **Export Aligned Diff CSV** or **Export LaTeX Figures (PNG + EPS)**.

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

The 6 GMLC common grid services are documented across all 5 ESI phases in `lifecycles/` (reflecting the unified `egot-server` mTLS architecture and `TariffProfile` → `Bill` → `PPY` settlement flow):

- `lifecycles/energy_scheduling.md` (Day-Ahead hourly `FlowReservation`)
- `lifecycles/regulation.md` (5-min EIM `FlowReservation`)
- `lifecycles/reserve.md` (`FlowReservation` + `EDevice` `/lsl`)
- `lifecycles/blackstart.md` (DR `EndDeviceControl` cold-load pickup + DERP Frequency-Watt)
- `lifecycles/frequency_response.md` (`DER`/`DERP` Frequency-Watt — readable/configurable via `DER`/`DERCurve` routes; transient dynamics are out of scope for OpenDSS steady-state simulation)
- `lifecycles/voltage_management.md` (`DER`/`DERP` Volt-Var `CurveType=11` — closed-loop in OpenDSS)

## Physics-Based DER Models, DHW Disaggregation, ESI Privacy & LaTeX Figures

### 1. Physics-Based DER State Models & `dhw-event-gen` Coupling (`scripts/der_models.py`, `scripts/dhw_coupling.py` & `docs/der_models.md`)

When `der_type` (or `appliance_role`) is specified on a DER entry in `--topology` (`water_heater`, `hvac`, `battery`, `pv`, or `appliance`: `cw`, `dw`, `dryer`), `scripts/egot_sim.py` steps an explicit discrete-time physical state model (and falls back to generic profile dispatch when omitted):

- **`water_heater` (`WaterHeaterModel`) & `hvac` (`ETPThermalModel`):** 1st-order Equivalent Thermal Parameter (ETP) model with hysteresis deadband $[T_{\min}, T_{\max}]$, physical hot-water draw heat removal $Q_{\text{draw}}(t)$ driven by `Tylores/dhw-event-gen` `(hot_volume_gal, mains_temp_f)` schedules, dynamic thermal-headroom `/edev/{id}/lsl` & `FlowReservationRequest` sizing, and emergent **post-DR thermal rebound**.
- **`battery` (`BatteryStorageModel`):** State-of-charge ($\text{SoC}$) integrator with `capacity_kwh`, `[soc_min, soc_max]`, and asymmetric efficiencies $(\eta_c, \eta_d)$ clamping active bids/dispatch and inverter apparent-power reactive headroom.
- **`pv` (`SolarPVModel`):** Simulated-clock solar irradiance profile $P_{\text{avail}}(t)$ with IEEE 1547-2018 apparent-power circle clamping $|Q| \le \sqrt{S_{\text{rated}}^2 - P^2}$ during closed-loop Volt-Var (`CurveType=11`).
- **`appliance` (`ApplianceModel` — `cw`, `dw`, `dryer`):** Discrete multi-stage load cycles triggered by `extract_appliance_start_times` from the house's shared `(house_id, seed)` `dhw-event-gen` schedule, bidding exact remaining cycle energy without padded bids.
- **Option B — Disaggregated Base Load (Zero CSV Mutation):** When a house enables `dhw_profile`, an uncoordinated shadow pass computes $P_{\text{der,uncoord}}(t) \ge 0\;\text{kW}$ and updates `Load.<load_name>.kW = max(0, P_orig(t) - P_der_uncoord(t))` in OpenDSS memory at every step (never mutating source SMART-DS `.csv` files) while applying each controllable DER's full physical load to `Generator.<der>.kW`.

Full equations, parameter defaults, IEEE 2030.5 resource mappings, and academic references are documented in [docs/der_models.md](docs/der_models.md).

### 2. Post-Process ESI Privacy & Distinguishability Analysis (`scripts/analyze_privacy.py`)

Every live run automatically writes `traffic_stats.json`, `privacy_report.json`, and a booktabs LaTeX table `privacy_table.tex` into `<out-dir>` (and can also be re-run standalone with custom quantization bins):

```shell
uv run python scripts/analyze_privacy.py \
  --run-dir data/runs/manual-volt-var \
  --baseline-run-dir data/runs/manual-baseline \
  --p-bin-kw 2.0 --t-bin-s 300 --e-bin-kwh 0.25
```

### 3. Publication-Ready LaTeX Plots (`scripts/generate_dissertation_plots.py`)

Generate all four two-panel dissertation figures (`voltage_losses_comparison`, `energy_settlement`, `protocol_overhead`, and `privacy_analysis`) in **both 300-DPI `.png` and vector `.eps`** formats:

```shell
uv run python scripts/generate_dissertation_plots.py \
  --baseline data/runs/manual-baseline \
  --service data/runs/manual-volt-var \
  --out-dir data/figures
```

### 4. On-Demand IEEE 2030.5-2023 XSD Validation (`scripts/fetch_ieee_schemas.py` & `scripts/test_xsd_validation.py`)

IEEE 2030.5-2023 schema files (`sep.xsd`, `sep_wadl.xml`) are copyrighted by IEEE and fetched on demand into gitignored `.cache/ieee-2030.5/` for CGO-free `lxml` validation:

```shell
make fetch-ieee-schemas   # downloads & extracts IEEE 2030.5-2023 sep.xsd + sep_wadl.xml into .cache/
make validate-xsd         # validates live egot-server XML payloads & audits sep/sep.go schema parity
```

## OpenDSS Live Co-Simulation (`scripts/egot_sim.py`)

`scripts/egot_sim.py` couples OpenDSS (`model/IEEE13Nodeckt.dss` or any OEDISI / SMART-DS circuit) to `egot-server` over live, concurrent, per-DER mTLS across all 5 ESI lifecycle phases (`Registration → Scheduling → Operation → Verify → Settlement`), plus `--scenario baseline` for zero-dispatch reference runs (`scripts/export_feeder_graph.py` extracts feeder buses, coordinates, secondary flags, branches, and solved `pu` voltages to JSON).

### 1. Generate Client Certs and Feeder-Agnostic Topology JSON

```shell
make ssl-refresh
bash scripts/gen-ssl.sh clients 5

uv run python scripts/gen_topology.py \
  --ssl-dir ssl \
  --feeder IEEE13Nodeckt \
  --default-kv 0.24 \
  --buses 671,632,680 \
  --capacity-kw 50 \
  --output config/der_topology.json
```

See [config/der_topology.example.json](config/der_topology.example.json) for the schema (`feeder`, `default_kv`, `node_capacities`, optional `houses` with `dhw_profile`, and `ders` with `bus`, `house_id`, `appliance_role`, `kv`, `phases`, `cert`, `key`, `lfdi`, and 12-digit §6.3.3 `sfdi`, plus optional `der_type` and model overrides).

> **Swapping in OEDISI / SMART-DS Feeders & Secondary Base Voltage (`0.24 kV`):**
> No IEEE 13-node bus name (`671`) is hardcoded in live mode — point `--dss` at your OEDISI / SMART-DS master `.dss` file and pass a matching `--topology` JSON mapping DERs to secondary bus names. `default_kv` defaults to `0.24` kV (standard secondary) and is never silently overridden to `2.4` kV. On primary-only models such as `model/IEEE13Nodeckt.dss` where bus `671` operates at 4.16 kV L-L (2.4 kV L-N), either attach DERs to secondary buses behind a service transformer or explicitly set per-DER `kv` in your topology JSON.

### 2. Start `egot-server`

```shell
make run-server
```

### 3. Run Concurrent Live mTLS Co-Simulation

```shell
# 5-minute EIM (alternating injection / load absorption across steps)
uv run python scripts/egot_sim.py \
  --mode live \
  --dss model/IEEE13Nodeckt.dss \
  --server https://localhost:8443 \
  --ca ssl/ca.crt \
  --topology config/der_topology.json \
  --scenario eim \
  --step-seconds 300 \
  --steps 12 \
  --workers 5 \
  --out-dir data/runs/eim-run

# Closed-loop Volt-Var (CurveType=11: AllBusMagPu -> local curve eval -> kvar -> Solve -> MUP)
uv run python scripts/egot_sim.py \
  --mode live \
  --dss model/IEEE13Nodeckt.dss \
  --server https://localhost:8443 \
  --ca ssl/ca.crt \
  --topology config/der_topology.json \
  --scenario volt-var \
  --step-seconds 300 \
  --steps 12 \
  --workers 5 \
  --out-dir data/runs/volt-var-run

# Other scenarios: baseline, day-ahead (--step-seconds 3600), blackstart, reserve
# Use --workers 1 for deterministic debugging, or --mock-dss to smoke-test without opendssdirect.
```

Each live run exports step-level metrics (bus min/avg/max `pu`, losses `kW`, scheduled vs. `MUP`-verified `kWh`/`kvarh`, settled `Bill`/`PPY` credit, per-DER internal physics `der_state_trace`, Option B `disaggregation` diagnostics, and per-step HTTP status counts + p50/p95 latency) to `<out-dir>/<scenario>_steps.csv`, `<out-dir>/<scenario>_summary.json`, `<out-dir>/traffic_stats.json`, `<out-dir>/privacy_report.json`, and `<out-dir>/privacy_table.tex`.

### Offline CSV Replay

```shell
uv run python scripts/egot_sim.py \
  --mode offline \
  --dss model/IEEE13Nodeckt.dss \
  --offline-csv data/runs/my_telemetry.csv \
  --out-dir data/runs/offline-replay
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
|---|---|
| Physics-based DER models, DHW coupling & IEEE 2030.5 mappings | [docs/der_models.md](docs/der_models.md) |
| GMLC Grid Service ESI lifecycles (6 services × 5 phases) | [lifecycles/](lifecycles/) |
| CSIP smart inverter profile notes | [sep/CSIP.md](sep/CSIP.md) |
