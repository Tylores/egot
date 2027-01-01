---
name: scale-10k-check
description: Verify mTLS identity, SQLite durability and 1,000 to 10,000 client performance for changes to internal/tlsutil/, pkg/egotclient/, cmd/egot-client/, internal/store/, internal/registry/, internal/operator/service.go or settlement paths.
---

# Check fleet correctness and scale

Work from the repository root. Use `TestScaleMTLSFleet` in
`pkg/egotclient/scale_test.go` with its temporary database and per-device
certificates. Leave development PKI and the user's database untouched.

## 1. Establish correctness

Record the revision, Go version, host memory, descriptor limit (`ulimit -n`)
and requested client count. Compare revisions using matching hardware, flags
and race mode. The short suite caps the fleet at 100. An existing
`EGOT_SCALE_CLIENTS` setting overrides the test flag.

```sh
EGOT_SCALE_CLIENTS=1000 go test -race -count=1 -v ./pkg/egotclient/... ./internal/store/... ./internal/registry/...
go test -race -count=1 ./cmd/egot-client ./internal/egotserver ./internal/operator
```

- Check `TestClientSessionResumptionAndBurstReuse` and `TestScaleMTLSFleet`.
  Each registration Location must match that client's unpadded SFDI.
  Require `COUNT(DISTINCT owner_id) == numClients` after the final flush.
- Check `TestMUPReadingsConcurrentBatchedWritesZeroBusy` for zero failed
  appends and the expected row count. Inspect output for `SQLITE_BUSY` and
  database lock errors. Investigate any occurrence. The fleet summary counts
  HTTP errors and does not expose a separate SQLite retry counter.
- Check `TestMUPGroupCommitErrors`, `TestMUPShutdownDrain`,
  `TestRegistryCacheReloadAndUpdates` and `TestLoadCloseNoGoroutineLeaks`.
  For worker changes also run `uv run pytest -v -rs scripts/test_fleet_contract.py`.

## 2. Measure without the race detector

Run the 1,000-client baseline first. Use the second command for a 10,000-client
measurement when the host has enough memory and descriptors. Report the actual
size tested. Leave host limits unchanged.

```sh
EGOT_SCALE_CLIENTS=1000 go test -count=1 -v -timeout 15m -run '^TestScaleMTLSFleet$' ./pkg/egotclient -args -egot.scale-concurrency=256 -egot.scale-steps=12
EGOT_SCALE_CLIENTS=10000 go test -count=1 -v -timeout 30m -run '^TestScaleMTLSFleet$' ./pkg/egotclient -args -egot.scale-concurrency=256 -egot.scale-steps=12
```

Read the `SCALE BENCHMARK PASS` line and check the logged settings. Require
zero HTTP errors and four persisted channels per client per step.

| Clients | Steps | Distinct owners | Expected rows |
| --- | --- | --- | --- |
| 1,000 | 12 | 1,000 | 48,000 |
| 10,000 | 12 | 10,000 | 480,000 |

## 3. Verify teardown and report

Inspect cleanup of idle transports, server, registry, writer and database.
For lifetime changes, compare goroutine and open descriptor counts before
setup and after cleanup across repeated cycles in the same process. Use
`runtime.NumGoroutine()` and, on Linux, `/proc/self/fd` from the test process.
Allow outstanding cleanup to finish and investigate sustained growth. If the
test lacks those measurements, report the gap. Process exit alone masks leaks.

Report client count, concurrency, steps, race mode, setup and registration
times, average step latency, requests, errors, flushes, rows, owners and peak
RSS. Identify the memory source when comparing platforms. The Linux test
reads VmHWM and falls back to Go runtime memory statistics elsewhere.
Measure end-of-run settlement separately for operator changes. The 12-step
fleet test covers registration and ingestion only.
