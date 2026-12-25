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

2. **Build and run `egot-server`:**
   ```shell
   make build-server
   make run-server
   # Optional overrides:
   # make run-server EGOT_ADDR=localhost:8443 EGOT_DB=data/egot.db EGOT_SSL=./ssl
   ```

3. **Run tests:**
   ```shell
   go vet ./...
   go test -race ./...
   python3 -m unittest -v scripts/test_egot_sim_live.py
   ```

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

`scripts/egot_sim.py` couples OpenDSS (`model/IEEE13Nodeckt.dss` or any OEDISI / SMART-DS circuit) to `egot-server` over live, concurrent, per-DER mTLS across all 5 ESI lifecycle phases (`Registration → Scheduling → Operation → Verify → Settlement`).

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
