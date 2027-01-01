# SQLite and meter persistence

## Connections and lookup

- Keep one writer with `MaxOpenConns(1)` and `_txlock=immediate`. For file
  databases, enable WAL on the writer only. Route ordinary reads to `ReadDB()`.
  Preserve the shared connection behavior for in-memory databases.
- Build DSNs in `SQLiteDSNs` with `net/url`. Escape plain paths, merge existing
  `file:` parameters and set `_pragma` per connection. Retain busy timeouts,
  `query_only(ON)` on readers and a modest per-reader `cache_size(-8000)`.
- Keep registry authorization and SFDI lookup in synchronized bidirectional
  caches. Publish changes only after commit. Reload after direct bulk inserts.
  Use the reader pool for fallback queries. Batch imports and propagate errors.
- Use literal byte-order prefix ranges (`key >= ? AND key < ?`) and the
  `(owner_id, key)` index. Reuse the prefix helpers for edge cases. Avoid
  wildcard LIKE scans. Prefer error-returning methods on critical paths.
  Distinguish missing keys from SQL, iteration and gob decode errors.

## MUP writes

- Serialize appends, flush barriers, deletes and clear operations through
  `mupWriterLoop`. Clear operational KV and readings in one transaction,
  preserving authorized devices. Let blocked callers observe cancellation.
- Acknowledge a request only after its last chunk commits. On group failure,
  isolate failed rows and return the error to each affected caller. A later
  successful barrier cannot stand in for an earlier failed acknowledgement.
- Keep the UNIQUE index and `ON CONFLICT DO UPDATE` target identical across
  schema, migrations and inserts. The key is
  `(owner_id, mup_id, mmr_mrid, start_time, duration, uom, flow_direction)`.
  Derive missing meter IDs from stable channel identity, including multiplier.
  Preserve ReadingType metadata, explicit zeros and PUT replacement semantics.
- Keep load and close safe on repetition. Wait for queued work before closing
  connections. Test migration, retry after restart, partial failures, concurrent
  reset and shutdown with temporary databases.

Check `TestStoreDSNs`, `TestLiteralPrefixes`, `TestMUPGroupCommitErrors`,
`TestMUPRepeatedPOSTAndPUT`, `TestMUPAtomicClearAndDelete`, `TestMUPLegacyMigration`
and `TestMUPShutdownDrain`. Use the [fleet skill](../../.agents/skills/scale-10k-check/SKILL.md)
for concurrency and throughput changes.
