# ESI Lifecycle Sequence Diagrams: Blackstart & Cold Load Pickup

This document covers the client/server interactions and sequence diagrams for the **Blackstart** grid service (cold-start recovery, islanded restoration, and staggered feeder cold load pickup) across all 5 ESI lifecycle phases on the unified `egot-server` mTLS architecture, aligned with IEEE 2030.5 CSIP test procedures.

> [!NOTE]
> Since IEEE Std 2030.5 lacks a native, dedicated 'Blackstart' resource, the ESI boundary maps this service to standard schemas:
> 1. **Demand Response (DR) function set**: Coordinates staggered load shedding and sequential reconnection of controllable loads (Cold Load Pickup) via `LoadShedAvailability` (`/edev/{sfdi}/lsl`) and `EndDeviceControl` (`/dr/1/actedc`), preventing post-outage thermal rebound from overloading feeder transformers.
> 2. **DER Control (DERP) function set**: Serves local inverter droop curves (`DERCurve` `/derp/1/dc`) over IEEE 2030.5 during restoration phases.

---

## 1. Registration

During Registration, each DER client connects directly to `egot-server` over TLS 1.2+ mTLS, synchronizes with the simulated clock, registers its `EndDevice`, posts its initial `LoadShedAvailability` (`/lsl`), discovers `DR` programs, and registers its `MirrorUsagePoint`.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Operator->>Server: POST /operator/clock (Pin or advance simulated clock)
    Server-->>Operator: 200 OK (Current simulated epoch)

    Note over Client, Server: [CORE-001] Direct mTLS Handshake (LFDI & 12-digit §6.3.3 SFDI verified)

    Client->>Server: GET /dcap (Discover root DeviceCapability links)
    Server-->>Client: 200 OK (DeviceCapability: /tm, /edev, /derp, /dr, /mup, /tp, /bill, /ppy)

    Client->>Server: GET /tm (Retrieve Server Time for sync)
    Note over Server: [CORE-005] Confirm quality metric = 7 (SimClock / TimeOfUse)
    Server-->>Client: 200 OK (Time resource with quality = 7)

    Client->>Server: POST /edev (EndDevice LFDI / SFDI payload)
    Server-->>Client: 201 Created (Location: /edev/{sfdi})

    Client->>Server: POST /edev/{sfdi}/rg (Registration PIN verification)
    Note over Server: [CORE-003] / [BASIC-001] Verify peer cert LFDI matches and PIN is 111115
    Server-->>Client: 201 Created

    Client->>Server: POST /edev/{sfdi}/lsl (Register sheddable capacity & thermal headroom)
    Server-->>Client: 201 Created

    Client->>Server: GET /dr (Discover available DemandResponseProgramList)
    Server-->>Client: 200 OK (DemandResponseProgramList with pollRate=900)

    Client->>Server: POST /mup (Register MirrorUsagePoint for cold-load pickup telemetry)
    Server-->>Client: 201 Created (Location: /mup/{mup_id})
```

---

## 2. Scheduling

In the Scheduling phase, TCL and deferrable-appliance clients update `/edev/{sfdi}/lsl` with their dynamic thermal/cycle headroom, the Operator dispatches feeder-aware cold-load pickup events via `POST /operator/dr`, and clients fetch or subscribe to scheduled `EndDeviceControl` lists and `DERCurve` resources.

### Option A: Polling Interaction
```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Client->>Server: POST /edev/{sfdi}/lsl (Refresh dynamic sheddablePower & thermal duration)
    Server-->>Client: 201 Created

    Operator->>Server: POST /operator/dr (Schedule staggered cold-load pickup within FeederTopology)
    Note over Server: Persist feeder-constrained EndDeviceControl events in unified store
    Server-->>Operator: 200 OK (scheduled_count)

    Note over Client: [CORE-003] Client polls at interval defined by pollRate (e.g. 900s)
    Client->>Server: GET /dr/1 (Fetch target DemandResponseProgram details)
    Server-->>Client: 200 OK (DemandResponseProgram)

    Client->>Server: GET /dr/1/edc (Discover scheduled EndDeviceControlList)
    Server-->>Client: 200 OK (EndDeviceControlList)

    Client->>Server: GET /derp/1/dc (Fetch active restoration DERCurveList)
    Server-->>Client: 200 OK (DERCurveList)
```

### Option B: Subscription/Notification
```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Client->>Server: POST /ntfy (Subscribe to EndDeviceControlList changes)
    Server-->>Client: 201 Created (Location: /ntfy/sub/5)

    Note over Operator, Server: [CORE-018] / [CORE-019] Cold-load pickup event scheduled via /operator/dr
    Operator->>Server: POST /operator/dr (Target restoration kW & FeederTopology)
    Server->>Client: POST /client/notification (Push updated EndDeviceControlList Notification)
    Client-->>Server: 204 No Content
```

---

## 3. Operation

During the Operation phase, each DER client fetches `/dr/1/actedc`, applies `randomizeStart` / `randomizeDuration` jitter so reconnecting loads do not slam the feeder simultaneously, enforces local ETP thermal comfort overrides (modeling post-DR thermal rebound after shed release), and OpenDSS solves feeder voltages and losses.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Client->>Server: GET /dr/1/actedc (Fetch Active EndDeviceControlList)
    Server-->>Client: 200 OK (ActiveEndDeviceControl detailing cold-load shed window)

    Note over Client: [CORE-021] Apply randomizeStart / randomizeDuration to stagger reconnection
    Note over Client: [BASIC-021] Priority Check: SP (Service Point) level supersedes SY (System) level
    Note over Client: Step ETP / appliance state (curtail load or trigger post-DR thermal rebound)
    Client->>Operator: Apply net load relief / rebound demand (Generator.{der}.kW) at bus
    Note over Operator: OpenDSS Solution.Solve() verifies feeder cold-load pickup stability
```

---

## 4. Verify

In the Verification phase, the client reports DR event lifecycle statuses, updates device status, logs fault/comfort-override alarms, and posts interval `MUP` energy and voltage readings.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"

    Note over Client: [CORE-022] / [BASIC-017] Response State Reporting
    Client->>Server: POST /rsps/1/rsp (Post Status = 1 [Received])
    Server-->>Client: 201 Created

    Note over Client: Event starts executing
    Client->>Server: POST /rsps/1/rsp (Post Status = 2 [Started])
    Server-->>Client: 201 Created

    Note over Client: [BASIC-028] Device Status Update
    Client->>Server: PUT /edev/{sfdi}/dstat (Periodically report EndDevice status)
    Server-->>Client: 204 No Content

    Note over Client: [BASIC-027] Alarm Logging (If fault or thermal safety override occurs)
    Client->>Server: POST /edev/{sfdi}/lel (POST LogEvent for fault / comfort override alarm)
    Server-->>Client: 201 Created

    Note over Client: [BASIC-029] Post verified Wh, VARh, and bus V readings with FlowDirection
    Client->>Server: POST /mup/{mup_id}/mr (MirrorMeterReadingList XML)
    Server-->>Client: 201 Created

    Note over Client: Event completes execution
    Client->>Server: POST /rsps/1/rsp (Post Status = 3 [Completed])
    Server-->>Client: 201 Created
```

---

## 5. Settlement

In the Settlement phase, `egot-server` reconciles `MUP`-verified cold-load curtailment delivery against `EndDeviceControl` commitments using the active `TariffProfile`, persisting settled credits to `Bill` and `PPY` for client retrieval over mTLS.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Operator->>Server: POST /operator/settlement (Reconcile DR curtailment against baseline/commitment)
    Note over Server: Read TariffProfile (/tp/1/rc/1/tti/1/cti) service rate
    Note over Server: Reconcile MUP verified Wh vs. active EndDeviceControl shed window
    Note over Server: Persist CustomerAccount Bill (/bill/{sfdi}/...) & Prepayment (/ppy/{sfdi}/ab)
    Server-->>Operator: 200 OK (Per-DER settlement records)

    Client->>Server: GET /tp/1/rc/1/tti/1/cti (Inspect active TariffProfile rate)
    Server-->>Client: 200 OK (ConsumptionTariffIntervalList)

    Client->>Server: GET /bill/{sfdi}/ca/1/actbp (Fetch active BillingPeriod settled credit)
    Server-->>Client: 200 OK (BillingPeriodList with billToDate credit)

    Client->>Server: GET /bill/{sfdi}/ca/1/ver (Fetch verified historical BillingReadingSet)
    Server-->>Client: 200 OK (BillingReadingSetList)

    Client->>Server: GET /ppy/{sfdi}/ab (Fetch Prepayment AccountBalance credit)
    Server-->>Client: 200 OK (AccountBalance with availableCredit)
```
