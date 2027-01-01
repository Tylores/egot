# Scheduling, demand response and settlement

## Dispatch

- Use the shared simulated clock. Take a consistent snapshot for related
  timestamps. Validate finite positive rates and bounded positive durations
  before unit conversion or slot allocation. Treat omitted defaults separately
  from explicit invalid values. Check time arithmetic for overflow.
- Carry the pair `(ownerSFDI, mRID)` through FlowReservation requests, dispatch,
  responses and persisted controls. Normalize device LFDIs before topology
  lookup. Honor the requested EIM or day-ahead window with feeder constraints.
- Scale sheddable power by its power-of-ten multiplier before comparing kW.
  Emit a unique event ID and an actionable reduction target for each DR event.
  Surface shortfalls. Keep diagnostics off protocol stdout.
- Supply required SEP fields such as energyAvailable, consumptionBlock, mRIDs
  and both Prepayment links. Use the [schema skill](../../.agents/skills/sep2-xsd-conformance/SKILL.md)
  when changing resources.

## Settlement

- GET and HEAD return the last committed summary without recomputation or
  writes. Serialize mutations with the service mutex. Fail settlement on a
  failed telemetry flush. Commit Bill, PPY and the summary in one transaction
  with `WriteBatch`. A failed write must leave the previous result intact.
- Retain stable `settlementID` values per run, owner and device. Repeating a
  run must leave one credit per device. Preserve sibling credits when repricing.
  If adding incremental settlement, credit only the delta since the last
  committed watermark and update it in the same transaction.
- Read one owner and time window at a time via `SettlementOwners` and
  `OwnerEnergy`. Avoid `GetAllEntries()` and `GetAllMUPReadingsByOwner()` on
  fleet paths. Group meters by owner and normalized `DeviceLFDI`.
- Prefer nonempty Wh data per MUP. Integrate W using actual or reliably inferred
  durations. Never silently assume an hour. Apply flow direction and multiplier
  once. Count only overlapping active DER and DR windows. Exclude canceled
  and superseded events. Keep gross directional compliance separate from net
  energy so equal imports and exports retain their respective credits.

Exercise `TestCompositeScheduling`, `TestDRMultiplierAndTopology`,
`TestInvalidOperatorInputs`, `TestSharedAccountMeters` and `TestEndOfRunSettlement`.
