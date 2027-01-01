# Fleet client and worker

These rules also cover the worker in `cmd/egot-client` and its JSON contract
with `scripts/egot_sim.py`.

## Per-device transport

- Share CA roots. Never give distinct client certificates an unscoped
  `tls.ClientSessionCache`. Go keys sessions by server name or remote address.
  Use `scopedSessionCache` with the certificate LFDI plus a delimiter for both
  Get and Put. Keep each transport bound to one leaf certificate.
- Keep connections alive through a multi-request burst. Use
  `MaxConnsPerHost: 1` and bounded concurrency. Under descriptor pressure
  call `CloseIdleConnections()` after the worker task. Avoid fleet-wide
  `DisableKeepAlives: true` and check file limits even for smaller fleets.
- Follow advertised links. Bound response reads, close bodies, reject empty
  successful responses when XML is required and propagate polling failures.
  Poll DR during fleet steps. Skip inactive controls, including
  `EventStatus.CurrentStatus >= 2`.

## Telemetry and shutdown

- Serialize flushes with `flushMu`. Snapshot a prefix under the buffer lock,
  release it during HTTP, then call `ClearPrefix(n)` only on success. Preserve
  concurrent additions. Bound samples with `maxBufferSamples` and surface
  overflow. Bound retries and keep the original batch stable until acknowledged.
- Derive ReadingSet mRIDs from the MUP, unit, direction and interval bounds.
  Verify retry behavior with `TestFlushMUPRetry`, `TestFlushMUPConcurrent` and
  `TestMUPBufferBound`.
- Select incoming commands against `ctx.Done()`. Ignore whitespace-only
  frames. Reserve stdout for JSON, handle SIGPIPE and check encoder errors.
  Return `ok: false` for canceled or incomplete batches. Use a fresh bounded
  context for the standalone final flush. Report any flush failure.
- Run `uv run pytest -v -rs scripts/test_fleet_contract.py` for worker changes.
  Follow the [fleet skill](../../.agents/skills/scale-10k-check/SKILL.md).
  Every fleet scale test must verify each registration Location against that
  certificate's SFDI and assert `COUNT(DISTINCT owner_id) == numClients`.
