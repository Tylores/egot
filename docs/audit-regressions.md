# Go backend audit regression checklist

The original review identified 30 findings. Its IDs preserve the original severity
of each finding across revisions. C means critical (11), H high (11), M medium (5)
and L low (3).

Find the relevant ID or subsystem below. Each row describes an expected outcome
and links to tests or implementation files from `eb57d60`. Check the individual
assertions before claiming coverage. A test may address only part of a finding.

For changes affecting XML or fleet behavior, use the
[SEP conformance skill](../.agents/skills/sep2-xsd-conformance/SKILL.md) or
[fleet scale skill](../.agents/skills/scale-10k-check/SKILL.md).
When reporting results, include the ID, revision, checks run and any gaps.

## Device identity and access

| ID | What to verify | Start here |
| --- | --- | --- |
| C1 | Session resumption preserves each certificate's identity. Each registration location ends in its own SFDI and the persisted owner count equals the fleet size. | [`TestClientSessionResumptionAndBurstReuse`](../pkg/egotclient/client_test.go), [`TestScaleMTLSFleet`](../pkg/egotclient/scale_test.go) |
| C2 | SEP requires a registered, verified client. Operator paths stay on the loopback admin handler with peer and cross-origin checks, including when the UI is disabled. Check operator-role authorization separately. The current listener trusts local processes. | [`TestSEPAccessBoundaries`](../internal/egotserver/server_test.go), [`cmd/egot-server/main.go`](../cmd/egot-server/main.go) |
| C3 | Device, bill and prepayment resources enforce ownership across methods and nested aliases. DER clients cannot change balances or global pricing. | [`TestSEPAccessBoundaries`](../internal/egotserver/server_test.go) |
| C4 | Authorization and reverse lookup use consistent cached identities after load and registration. Ordinary reads leave the SQLite writer available. | [`TestRegistryCacheReloadAndUpdates`](../internal/registry/registry_test.go), [`internal/registry/registry.go`](../internal/registry/registry.go) |

## Metering and SQLite

| ID | What to verify | Start here |
| --- | --- | --- |
| C5 | Success follows commit of the final chunk. A failed row reaches its caller while unrelated valid readings survive. A failed flush stops settlement. | [`TestMUPGroupCommitErrors`](../internal/store/mup_readings_test.go), [`test_failed_flush_prevents_settlement`](../scripts/test_fleet_contract.py) |
| C6 | Retries preserve the logical sample count, including missing meter IDs and after restart. PUT replacement and legacy migration keep distinct channels intact. | [`TestMUPRepeatedPOSTAndPUT`](../internal/store/mup_readings_test.go), [`TestMUPLegacyMigration`](../internal/store/mup_readings_test.go), [`TestMUPPersistenceAcrossRestart`](../internal/MUP/handler/handler_test.go) |
| H4 | Path and URI connections retain busy timeouts and read-only reader settings. Only the writer configures WAL. SFDI lookup avoids a full registry scan. | [`TestStoreDSNs`](../internal/store/store_test.go), [`internal/registry/registry.go`](../internal/registry/registry.go) |
| H5 | Clear and delete are ordered with queued writes. Cancellation and shutdown drain predictably. Settlement reads bounded owner windows and commits related writes together. | [`TestMUPAtomicClearAndDelete`](../internal/store/mup_readings_test.go), [`TestMUPShutdownDrain`](../internal/store/mup_readings_test.go), [`internal/store/settlement.go`](../internal/store/settlement.go) |
| H6 | Prefix queries treat wildcard characters literally and support indexed owner lookups. Read and decode errors reach callers that depend on complete results. | [`TestLiteralPrefixes`](../internal/store/store_test.go), [`TestStoreReadErrors`](../internal/store/store_test.go) |
| M3 | Check escaped paths, transaction modes, cache budgets and indexes. Repeated load does not leak resources. Failed certificate imports roll back. | [`TestStoreDSNs`](../internal/store/store_test.go), [`TestLoadCloseNoGoroutineLeaks`](../internal/store/store_test.go), [`TestRegistryBulkRollback`](../internal/registry/registry_test.go) |
| L1 | Every test closes its loaded stores, including before reopening the same file. | [`TestSaveLoad`](../internal/store/store_test.go), [`internal/store/store_test.go`](../internal/store/store_test.go) |

## Scheduling and settlement

| ID | What to verify | Start here |
| --- | --- | --- |
| C7 | GET returns the last committed summary without writes. Concurrent repeats of the same run leave one set of credits. Failed writes roll back the summary, Bill and PPY together. | [`TestEndOfRunSettlement`](../internal/operator/service_test.go), [`internal/operator/settlement_service.go`](../internal/operator/settlement_service.go) |
| C8 | Equal reservation IDs under different owners yield separate controls and responses. Meters under one account are grouped by normalized device identity. | [`TestCompositeScheduling`](../internal/operator/service_test.go), [`TestSharedAccountMeters`](../internal/operator/service_test.go) |
| H8 | Validate rates and durations. Check active intervals, gross versus net energy, per-meter Wh preference and W integration. Verify DR multipliers, reduction instructions, shortfall, event IDs and feeder limits in both scheduling windows. | [`TestInvalidOperatorInputs`](../internal/operator/service_test.go), [`TestSharedAccountMeters`](../internal/operator/service_test.go), [`TestServiceTariffAndDR`](../internal/operator/service_test.go), [`TestDRMultiplierAndTopology`](../internal/operator/service_test.go) |
| M4 | Apply the same scaled power limits on reservation POST and PUT. Check clock swaps, consistent snapshots, time bounds and registered route links. | [`internal/FlowReservation/handler/handler.go`](../internal/FlowReservation/handler/handler.go), [`TestConcurrentClockSwap`](../internal/TimeOfUse/handler/handler_test.go), [`TestSnapshotAndInvalidUpdates`](../internal/simclock/clock_test.go), [`TestLinksAndMuxParity`](../internal/routes/routes_test.go) |

## SEP handlers and XML

| ID | What to verify | Start here |
| --- | --- | --- |
| C10 | Signed and unsigned percent controls round-trip as element text. Generated mRIDs are valid hex and malformed binary fields fail decoding. | [`TestControlSimpleContent`](../sep/utils_test.go), [`TestStrictXML`](../sep/utils_test.go) |
| C11 | Creating a minimal EndDeviceControl initializes its embedded event chain safely and returns a usable location. | [`TestCSIPResourceLifecycle`](../internal/egotserver/server_test.go), [`internal/DR/handler/handler.go`](../internal/DR/handler/handler.go) |
| H7 | Validate live tariff, RateComponent, Bill, PPY, reservation response and control XML. Assert mandatory links, energy, mRIDs, consumption blocks and explicit false controls. | [`scripts/test_xsd_validation.py`](../scripts/test_xsd_validation.py), [`TestControlSimpleContent`](../sep/utils_test.go) |
| H10 | Check body limits, device identity, typed keys, unique IDs, XML errors, registration validation, method handling, status and headers. Follow returned locations through updates and deletion. Check pagination, totals and root namespaces. | [`TestSEPAccessBoundaries`](../internal/egotserver/server_test.go), [`TestCSIPResourceLifecycle`](../internal/egotserver/server_test.go), [`TestApplyListQuery`](../sep/utils_test.go), [`TestRootNamespace`](../sep/utils_test.go) |
| H11 | Static device capabilities marshal once per handler with errors propagated. Rebuilding the mux should leave no background cache workers. | [`internal/DCAP/handler/handler.go`](../internal/DCAP/handler/handler.go), [`internal/egotserver/server.go`](../internal/egotserver/server.go) |
| M2 | Compare scalar widths, multipliers, zero values, time offsets and quality, current links, tariff fields and curve constraints to the 2023 schema. Preserve ReadingType metadata through storage. | [`sep/sep.go`](../sep/sep.go), [`TestTimeZoneOffsets`](../sep/utils_test.go), [`TestDERCurveStorage`](../internal/DER/handler/handler_test.go), [`TestReadingTypePersistence`](../internal/store/mup_readings_test.go) |
| L2 | Dispatch diagnostics stay off worker stdout. SEP validation failures return XML errors with reason codes and the SEP content type. | [`internal/operator/feeder_aware.go`](../internal/operator/feeder_aware.go), [`TestCSIPResourceLifecycle`](../internal/egotserver/server_test.go) |

## Fleet and process lifecycle

| ID | What to verify | Start here |
| --- | --- | --- |
| C9 | Open UI streams close promptly. Both listeners have time to drain active requests before the final telemetry flush and database close. | [`TestShutdownWithOpenSSE`](../internal/egotserver/server_test.go), [`cmd/egot-server/main.go`](../cmd/egot-server/main.go) |
| H1 | Reuse connections within a client burst and bound idle sockets under descriptor pressure. Measure memory, errors and timing at the actual fleet size. | [`TestClientSessionResumptionAndBurstReuse`](../pkg/egotclient/client_test.go), [`TestScaleMTLSFleet`](../pkg/egotclient/scale_test.go) |
| H2 | Concurrent flushes preserve new samples. Retries keep stable IDs and remove only acknowledged samples. Outages keep buffering and retry frequency bounded. | [`TestFlushMUPConcurrent`](../pkg/egotclient/client_test.go), [`TestFlushMUPRetry`](../pkg/egotclient/client_test.go), [`TestMUPBufferBound`](../pkg/egotclient/client_test.go) |
| H3 | Idle workers exit on cancellation. Partial commands and broken output report failure. Standalone shutdown gives the final flush a fresh bounded context. | [`cmd/egot-client/main.go`](../cmd/egot-client/main.go), [`scripts/test_fleet_contract.py`](../scripts/test_fleet_contract.py) |
| H9 | Startup and listener failures return through cleanup. Exercise a local bind failure and check for orderly termination and closed storage. | [`cmd/egot-server/main.go`](../cmd/egot-server/main.go) |
| M1 | Bound response size, reject missing expected XML, propagate polling failures, follow advertised links, skip inactive controls and release client connections. Check DR polling in fleet steps. | [`TestClientResponseBounds`](../pkg/egotclient/client_test.go), [`TestRunControlStepPollErrors`](../pkg/egotclient/client_test.go), [`TestExtractControlCommandSkipsInactiveEvents`](../pkg/egotclient/client_test.go) |
| M5 | Stop and reap managed simulations within a bounded time. Preserve portable CA paths, TLS 1.2 AEAD suites and TLS 1.3 support. | [`internal/webui`](../internal/webui), [`internal/tlsutil/tlsutil.go`](../internal/tlsutil/tlsutil.go) |
| L3 | Release signal subscriptions, ignore blank worker lines and use a TLS-serving integration fixture. Check the negotiated protocol before claiming HTTP/2 coverage. | [`cmd/egot-server/main.go`](../cmd/egot-server/main.go), [`cmd/egot-client/main.go`](../cmd/egot-client/main.go), [`TestEndToEndMTLSClosedLoopSmoke`](../internal/egotserver/server_test.go) |
