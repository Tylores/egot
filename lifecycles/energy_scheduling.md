# ESI Lifecycle Sequence Diagrams: Energy Scheduling

This document covers the client/server interactions and sequence diagrams for the **Energy Scheduling** grid service (longer-term / Day-Ahead hourly power injection and flexible-load schedules) across all 5 ESI lifecycle phases on the unified `egot-server` mTLS architecture, aligned with IEEE 2030.5 CSIP test procedures.

---

## 1. Registration

During Registration, each DER client establishes a direct TLS 1.2+ mTLS session with `egot-server` (`r.TLS.PeerCertificates`), discovers capabilities, synchronizes with the simulated/server clock, and registers its `EndDevice` and `MirrorUsagePoint`.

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

    Client->>Server: POST /edev/{sfdi}/lsl (Advertise initial LoadShedAvailability headroom)
    Server-->>Client: 201 Created

    Client->>Server: GET /edev/{sfdi}/der (Discover associated DER instances)
    Note over Server: [CORE-009] Retrieve DER capability registration links
    Server-->>Client: 200 OK (DERList)

    Client->>Server: POST /mup (Register MirrorUsagePoint for verification telemetry)
    Server-->>Client: 201 Created (Location: /mup/{mup_id})
```

---

## 2. Scheduling

In the Scheduling phase, each DER client computes its physical flexibility envelope (`der_models.py`) and posts a `FlowReservationRequest`, after which the Grid Operator invokes feeder-aware Day-Ahead scheduling (`POST /operator/schedule`) to issue `FlowReservationResponse` and `DERControl` allocations.

### Option A: Polling Interaction
```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Client->>Server: POST /edev/{sfdi}/frq (Create hourly FlowReservationRequest)
    Note over Server: [CORE-009] Validate Day-Ahead duration (3600s+) & device headroom
    Server-->>Client: 201 Created (Location: /frq/{mrid})

    Operator->>Server: POST /operator/schedule (window="day_ahead", FeederTopology capacities)
    Note over Server: Feeder-aware scheduler allocates FlowReservationResponse + ActiveDERControl
    Server-->>Operator: 200 OK (scheduled_count)

    Note over Client: [CORE-003] Client polls at interval defined by pollRate (e.g. 900s)
    Client->>Server: GET /edev/{sfdi}/frp (Fetch approved FlowReservationResponseList)
    Server-->>Client: 200 OK (FlowReservationResponse with status [Accepted])
```

### Option B: Subscription/Notification
```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Client->>Server: POST /ntfy (Subscribe to FlowReservationResponse resource changes)
    Server-->>Client: 201 Created (Location: /ntfy/sub/7)

    Note over Operator, Server: [CORE-018] / [CORE-019] Schedule changes or emergency updates applied via /operator/schedule
    Operator->>Server: POST /operator/schedule (Updated Day-Ahead target & FeederTopology)
    Server->>Client: POST /client/notification (Push updated FlowReservationResponse Notification)
    Client-->>Server: 204 No Content
```

---

## 3. Operation

During the Operation phase, the DER client fetches active `DERControl` / `FlowReservationResponse` dispatches, applies randomization and priority rules, steps its local physical model (e.g., BESS SoC, PV irradiance, ETP thermal state, or deferrable cycle stage), and OpenDSS solves the resulting distribution feeder power flow.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Client->>Server: GET /derp/1/actderc (Fetch Active DERControlList)
    Server-->>Client: 200 OK (DERControlList with opModFixedW setpoint)

    Note over Client: [CORE-021] Apply randomizeStart / randomizeDuration to schedule transitions
    Note over Client: [BASIC-021] Priority Check: Verify schedule priority rules
    Note over Client: Step local DER physical model within SoC / thermal / irradiance bounds
    Client->>Operator: Apply scheduled active power (Generator.{der}.kW) to feeder bus
    Note over Operator: Single-threaded OpenDSS Solution.Solve() computes bus voltages & losses
```

---

## 4. Verify

In the Verification phase, each DER client posts `MirrorMeterReading` (`Wh`, `VARh`, `V`) payloads with explicit `ReadingType.FlowDirection` (`19` Reverse injection / `1` Forward load), confirms execution via `ResponseSet`, and logs status or alarms.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"

    Note over Client: [CORE-022] / [BASIC-017] Response State Reporting
    Client->>Server: POST /rsps/1/rsp (Post Status = 1 [Received])
    Server-->>Client: 201 Created

    Note over Client: Event starts executing (Schedule active window begins)
    Client->>Server: POST /rsps/1/rsp (Post Status = 2 [Started])
    Server-->>Client: 201 Created

    Note over Client: [BASIC-028] Inverter Status Update
    Client->>Server: PUT /der/1/ders (Periodically report device/inverter status)
    Server-->>Client: 204 No Content

    Note over Client: [BASIC-027] Alarm Logging (If schedule validation fails locally)
    Client->>Server: POST /edev/{sfdi}/lel (POST LogEvent for scheduler alarm)
    Server-->>Client: 201 Created

    Note over Client: [BASIC-029] Post interval Wh, VARh, and bus V readings with FlowDirection
    Client->>Server: POST /mup/{mup_id}/mr (MirrorMeterReadingList XML)
    Server-->>Client: 201 Created

    Note over Client: Event completes execution (Schedule window ends)
    Client->>Server: POST /rsps/1/rsp (Post Status = 3 [Completed])
    Server-->>Client: 201 Created
```

---

## 5. Settlement

In the Settlement phase, `egot-server` reconciles `MUP`-verified `Wh` delivery against the scheduled reservation using the active `TariffProfile` service rate, persists `Bill` (`BillingPeriod` + `BillingReadingSet`) and `PPY` (`AccountBalance`) credits in the unified SQLite store, and serves them back to each DER client over mTLS.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Operator->>Server: POST /operator/settlement (Trigger interval energy & compliance reconciliation)
    Note over Server: Read TariffProfile (/tp/1/rc/1/tti/1/cti) service rate
    Note over Server: Reconcile MUP FlowDirection Wh vs. scheduled FlowReservationResponse
    Note over Server: Persist CustomerAccount Bill (/bill/{sfdi}/...) & Prepayment (/ppy/{sfdi}/ab)
    Server-->>Operator: 200 OK (Per-DER settlement records & credit hrefs)

    Client->>Server: GET /tp/1/rc/1/tti/1/cti (Inspect active TariffProfile service rate)
    Server-->>Client: 200 OK (ConsumptionTariffIntervalList)

    Client->>Server: GET /bill/{sfdi}/ca/1/actbp (Read settled BillingPeriod credit)
    Server-->>Client: 200 OK (BillingPeriodList with billToDate milli-USD credit)

    Client->>Server: GET /bill/{sfdi}/ca/1/ver (Read verified historical BillingReadingSet)
    Server-->>Client: 200 OK (BillingReadingSetList)

    Client->>Server: GET /ppy/{sfdi}/ab (Read updated Prepayment AccountBalance credit)
    Server-->>Client: 200 OK (AccountBalance with availableCredit)
```
