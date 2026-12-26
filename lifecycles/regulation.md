# ESI Lifecycle Sequence Diagrams: Regulation

This document covers the client/server interactions and sequence diagrams for the **Regulation** grid service (fast active power tracking / 5-minute Energy Imbalance Market regulation) across all 5 ESI lifecycle phases on the unified `egot-server` mTLS architecture, aligned with IEEE 2030.5 CSIP test procedures.

---

## 1. Registration

During Registration, each DER client establishes a direct TLS 1.2+ mTLS session with `egot-server`, discovers capabilities, synchronizes with the simulated clock, and registers its `EndDevice` and `MirrorUsagePoint`.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Operator->>Server: POST /operator/clock (Advance simulated clock by 300s EIM step)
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

    Client->>Server: GET /edev/{sfdi}/der (Discover associated DER instances)
    Note over Server: [CORE-009] Retrieve DER capability registration links
    Server-->>Client: 200 OK (DERList)

    Client->>Server: POST /mup (Register MirrorUsagePoint for 5-minute EIM telemetry)
    Server-->>Client: 201 Created (Location: /mup/{mup_id})
```

---

## 2. Scheduling

In the Scheduling phase, each DER client submits a bidirectional 5-minute (`300s`) `FlowReservationRequest` (`+kW` injection or `-kW` flexible load/charging bounded by physical SoC / ETP thermal headroom), and `POST /operator/schedule` allocates feeder-safe `FlowReservationResponse` and `DERControl` dispatches.

### Option A: Polling Interaction
```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Client->>Server: POST /edev/{sfdi}/frq (Create 300s EIM FlowReservationRequest)
    Note over Server: [CORE-009] Validate 300s EIM duration & signed powerRequested
    Server-->>Client: 201 Created (Location: /frq/{mrid})

    Operator->>Server: POST /operator/schedule (5-min target kW + FeederTopology capacities)
    Note over Server: Feeder-aware scheduler writes FlowReservationResponse & ActiveDERControl
    Server-->>Operator: 200 OK (scheduled_count)

    Note over Client: [CORE-003] Client polls at interval defined by pollRate (e.g. 300s / 900s)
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

    Client->>Server: POST /ntfy (Subscribe to FlowReservationResponse list changes)
    Server-->>Client: 201 Created (Location: /ntfy/sub/8)

    Note over Operator, Server: [CORE-018] / [CORE-019] Dynamic 5-min EIM dispatch applied via /operator/schedule
    Operator->>Server: POST /operator/schedule (Updated 5-minute EIM target)
    Server->>Client: POST /client/notification (Push updated FlowReservationResponse Notification)
    Client-->>Server: 204 No Content
```

---

## 3. Operation

During the Operation phase, the client fetches active `DERControl` setpoints, applies event randomization and priority rules, modulates active power injection (`+kW`) or absorption (`-kW`) within behind-the-meter physical state bounds, and OpenDSS solves the 5-minute distribution power flow.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Client->>Server: GET /derp/1/actderc (Fetch Active DER Controls)
    Server-->>Client: 200 OK (DERControlList with active 5-min opModFixedW regulation signal)

    Note over Client: [CORE-021] Client applies randomizeStart / randomizeDuration values
    Note over Client: [BASIC-021] Priority Check: SP (Service Point) level supersedes SY (System) level
    Note over Client: Clamp & execute signed active power (kW) against physical SoC / ETP state
    Client->>Operator: Apply Generator.{der}.kW (+inject / -absorb) at secondary bus
    Note over Operator: OpenDSS Solution.Solve() updates feeder voltages & line losses
```

---

## 4. Verify

In the Verification phase, the client posts 5-minute `MirrorMeterReading` (`Wh`, `VARh`, `V`) payloads with explicit `FlowDirection` (`19` Reverse injection / `1` Forward absorption), reports execution state transitions, and logs alarms if tracking error exceeds tolerance.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"

    Note over Client: [CORE-022] / [BASIC-017] Response State Reporting
    Client->>Server: POST /rsps/1/rsp (Post Status = 1 [Received])
    Server-->>Client: 201 Created

    Note over Client: Event starts executing (Dynamic tracking begins)
    Client->>Server: POST /rsps/1/rsp (Post Status = 2 [Started])
    Server-->>Client: 201 Created

    Note over Client: [BASIC-028] Inverter Status Update
    Client->>Server: PUT /der/1/ders (Periodically report device/inverter status)
    Server-->>Client: 204 No Content

    Note over Client: [BASIC-027] Alarm Logging (If active power tracking error exceeds limit)
    Client->>Server: POST /edev/{sfdi}/lel (POST LogEvent for tracking deviation alert)
    Server-->>Client: 201 Created

    Note over Client: [BASIC-029] Upload 5-minute Wh (FlowDirection=19 or 1), VARh, and V readings
    Client->>Server: POST /mup/{mup_id}/mr (MirrorMeterReadingList XML)
    Server-->>Client: 201 Created

    Note over Client: Event completes execution
    Client->>Server: POST /rsps/1/rsp (Post Status = 3 [Completed])
    Server-->>Client: 201 Created
```

---

## 5. Settlement

In the Settlement phase, 5-minute `MUP` telemetry is evaluated against the active `TariffProfile` rate and scheduled EIM dispatch to credit each DER's `Bill` and `PPY` (`AccountBalance`) over mTLS.

> [!NOTE]
> Fast sub-second regulation (e.g., 4-second PJM mileage) is structurally incompatible with the REST-based, client-driven polling architecture of IEEE 2030.5. To bridge this gap, the ESI boundary implements a **5-minute EIM interval verification & compliance metric**:
> - **5-minute Telemetry Aggregation**: Each DER uploads signed energy (`Wh` with IEC 61968-9 `FlowDirection=19` Reverse or `FlowDirection=1` Forward) at 5-minute intervals.
> - **Compliance & Energy Validation**: `internal/operator/settlement.go` integrates `MUP` readings against scheduled `DERControl` / `FlowReservationResponse` intervals.
> - **On-Protocol Credits**: `TariffProfile` → `Bill` (`BillingPeriod` / `BillingReadingSet`) → `PPY` (`AccountBalance`) resources expose settled credits directly over IEEE 2030.5.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Operator->>Server: POST /operator/settlement (Reconcile 5-minute EIM intervals)
    Note over Server: Read TariffProfile (/tp/1/rc/1/tti/1/cti) service rate
    Note over Server: Integrate signed MUP Wh (FlowDirection 19 vs. 1) & tracking compliance
    Note over Server: Update CustomerAccount Bill (/bill/{sfdi}/...) & Prepayment (/ppy/{sfdi}/ab)
    Server-->>Operator: 200 OK (Per-DER EIM settlement summary)

    Client->>Server: GET /tp/1/rc/1/tti/1/cti (Query active TariffProfile rate)
    Server-->>Client: 200 OK (ConsumptionTariffIntervalList)

    Client->>Server: GET /bill/{sfdi}/ca/1/actbp (Fetch active BillingPeriod settled credit)
    Server-->>Client: 200 OK (BillingPeriodList with billToDate credit)

    Client->>Server: GET /bill/{sfdi}/ca/1/ver (Fetch verified 5-minute BillingReadingSet)
    Server-->>Client: 200 OK (BillingReadingSetList)

    Client->>Server: GET /ppy/{sfdi}/ab (Fetch Prepayment AccountBalance credit)
    Server-->>Client: 200 OK (AccountBalance with availableCredit)
```
