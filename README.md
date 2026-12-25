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
  - `POST /operator/schedule` — schedules live `FlowReservationRequest`s (EIM 5-min, Day-Ahead hourly, or feeder-aware) and persists `FlowReservationResponse` (`/frp`) + `DERControl` (`/derp/1/derc`, `/derp/1/actderc`) records.
  - `POST /operator/settlement` — reconciles verified `MUP` telemetry against scheduled `DERControl` commitments using the active `TariffProfile` rate and writes settled credit records to `Bill` (`/bill/.../actbp`, `/bill/.../ver`) and `PPY` (`/ppy/.../ab`, `/ppy/.../cr`).
- **Excluded from `egot-server`:** `File`, `BRS`, `SDevice`, and separate `DERP` services.
- **Transport security:** Standard TLS 1.2+ mTLS directly on `egot-server` (peer certificates read directly from `r.TLS.PeerCertificates`, compatible with standard Go/Python TLS clients).

### Quick Start

1. **Generate local mTLS certificates** (requires `openssl`):
   ```shell
   make ssl-refresh
   make ssl-clients N=5   # optional: ssl/client-0001.crt ... ssl/client-0005.crt
   ```

2. **Build and run `egot-server`:**
   ```shell
   make build-server
   make run-server
   # Optional overrides:
   # make run-server EGOT_ADDR=localhost:8443 EGOT_DB=data/egot.db EGOT_SSL=./ssl
   ```

3. **Run tests:**
   ```shell
   go test -race ./...
   go vet ./...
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
- `lifecycles/frequency_response.md` (`DER`/`DERP` Frequency-Watt)
- `lifecycles/voltage_management.md` (`DER`/`DERP` Volt-Var)

## OpenDSS Simulation

The platform includes an OpenDSS distribution feeder simulation script using the IEEE 13-node feeder model:

- `scripts/egot_sim.py`: OpenDSS time-series feeder impact runner (currently reads CSV telemetry).
- `model/IEEE13Nodeckt.dss`: Standard IEEE 13-node distribution feeder model.

```shell
python3 scripts/egot_sim.py
```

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
