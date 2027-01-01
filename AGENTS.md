# EGoT

## Build and test

- `cmd/egot-server` is one Go binary for SEP, the operator API and Workbench.
  Keep Go dependencies CGO-free. Use `modernc.org/sqlite` for SQLite.
- Use Go 1.25 or compatible. Format changed Go files with `gofmt`.
  Run `go build ./...`, `go vet ./...` and `go test -race ./...` for Go changes.
- Use `uv sync`, `uv run python`, `make lint-python` and `make test-python`.
  Honor `EGOT_UV_BIN` when starting Python from Go.

## Identity and access

- Require `tls.RequireAndVerifyClientCert` on SEP. Never use
  `tls.VerifyClientCertIfGiven`. Use `identity.Authenticate` and `identity.From`
  for the registered leaf from verified chains. Ignore forwarded identities.
- Keep `/operator/*` off the SEP mux. Require operator-role authorization
  when mounting operator routes. The current admin listener trusts local
  processes and has no role check. Preserve loopback and cross-origin checks
  even with the UI off.
- For every method under `/edev/{id1}`, `/bill/{id1}` and `/ppy/{id1}`, require
  the caller's unpadded decimal SFDI. Return 403 on mismatch, including aliases.
  Never substitute another resource on a miss. Reject conflicting payload
  `DeviceLFDI` or `EndDeviceLFDI`.
- Deny DER writes to global data, tariff profiles, consumption tariff intervals
  and account balances. Keep traffic logs bounded and metadata-only.

## Resource lifetime

- Use `http.MaxBytesReader` for SEP and operator bodies (4 MiB), including
  chunked input. Bound client response reads with `io.LimitReader`.
- Return startup errors through cleanup. Send listener failures to the main
  shutdown path. Avoid `log.Fatalf` after loading the DB or inside goroutines.
- Stop SSE streams and managed children. Give each listener its own shutdown
  deadline. Drain mTLS requests, flush MUP writes, then close SQLite.
- Give background workers an explicit stop and wait path. Stop tickers.
  In tests use `defer s.Close()` or `t.Cleanup` after a successful load.

## Scoped guidance

- For an audit ID or a change to previously reviewed behavior, use the
  [audit regression checklist](docs/audit-regressions.md) to locate relevant tests.
- For SEP models, handlers and operator payloads, follow
  [sep2-xsd-conformance](.agents/skills/sep2-xsd-conformance/SKILL.md)
  and run `make validate-xsd`.
- For TLS, fleet, registry, store or operator performance changes, follow
  [scale-10k-check](.agents/skills/scale-10k-check/SKILL.md).
- For handler edits also read [SEP rules](sep/AGENTS.md). For
  `cmd/egot-client` read [client rules](pkg/egotclient/AGENTS.md).
  For registry changes read [store rules](internal/store/AGENTS.md).
- Report the checks run, skips and unverified outcomes.

## Data hygiene

Keep source DSS and CSV files under `model/` and `feeders/` immutable.
Use disposable databases and certificates for tests. Keep `*.db*`, `.cache/`,
`bin/`, `.venv/`, downloaded feeders, generated keys and `data/runs/` out of Git.
