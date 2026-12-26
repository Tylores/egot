# ESI Lifecycle Sequence Diagrams: Voltage Management

This document covers the client/server interactions and sequence diagrams for the **Voltage Management** grid service (closed-loop Volt-Var control `CurveType=11` / reactive power adjustment bounded by IEEE 1547-2018 apparent power $|Q| \le \sqrt{S_{\text{rated}}^2 - P^2}$) across all 5 ESI lifecycle phases on the unified `egot-server` mTLS architecture, aligned with IEEE 2030.5 CSIP test procedures.

---

## 1. Registration

During Registration, each DER client establishes a direct TLS 1.2+ mTLS session with `egot-server`, synchronizes with the simulated clock, registers its `EndDevice` and `MirrorUsagePoint`, and discovers assigned `DERProgram` instances.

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

    Client->>Server: GET /edev/{sfdi}/der (Discover associated DER instances)
    Note over Server: [CORE-009] Retrieve DER capability registration links
    Server-->>Client: 200 OK (DERList containing DER MRID)

    Client->>Server: GET /derp (Discover available DER Programs)
    Note over Server: [CORE-010] / [CORE-011] Query FSA assigned DER Programs
    Server-->>Client: 200 OK (DERProgramList with pollRate=900)

    Client->>Server: POST /mup (Register MirrorUsagePoint for Wh, VARh, and V telemetry)
    Server-->>Client: 201 Created (Location: /mup/{mup_id})
```

---

## 2. Scheduling

In the Scheduling phase, the DER client fetches or subscribes to `DERProgram`, `DefaultDERControl`, and `DERCurve` (`CurveType=11` Volt-Var) resources, and submits any accompanying active-power `FlowReservationRequest` scheduled via `POST /operator/schedule`.

### Option A: Polling Interaction
```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Note over Client: [CORE-003] Client polls at interval defined by pollRate (e.g. 900s)
    Client->>Server: GET /derp/1 (Fetch target DERProgram details)
    Server-->>Client: 200 OK (DERProgram detailing DefaultDERControl & Curve links)

    Client->>Server: GET /derp/1/dderc (Fetch DefaultDERControl)
    Note over Server: [CORE-012] Provide DefaultDERControl linking active Volt-Var curves
    Server-->>Client: 200 OK (DefaultDERControl)

    Client->>Server: GET /derp/1/dc (Fetch Volt-Var DERCurveList)
    Note over Server: [CORE-012] Provide DERCurve: CurveType=11 (Volt-Var) %Vnom -> %Qmax points
    Server-->>Client: 200 OK (DERCurveList)

    Client->>Server: POST /edev/{sfdi}/frq (Submit active power FlowReservationRequest)
    Server-->>Client: 201 Created (Location: /frq/{mrid})

    Operator->>Server: POST /operator/schedule (Allocate feeder-safe active power & DERControls)
    Server-->>Operator: 200 OK (scheduled_count)
```

### Option B: Subscription/Notification
```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Client->>Server: POST /ntfy (Subscribe to DERControlList changes)
    Server-->>Client: 201 Created (Location: /ntfy/sub/6)

    Note over Operator, Server: [CORE-018] / [CORE-019] Updated Volt-Var curve scheduled by Grid Operator
    Operator->>Server: POST /derp/1/derc (Schedule DERControl with opModVoltVar)
    Server->>Client: POST /client/notification (Push updated DERControlList Notification)
    Client-->>Server: 204 No Content
```

---

## 3. Operation

During the Operation phase, the client fetches `/derp/1/actderc`, senses local OpenDSS secondary bus voltage (`AllBusMagPu()` at nominal `0.24 kV`), interpolates `CurveType=11` locally, clamps reactive output to inverter apparent-power headroom $|Q| \le \sqrt{S_{\text{rated}}^2 - P^2}$, and applies `Generator.{der}.kvar` before `Solution.Solve()`.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Client->>Server: GET /derp/1/actderc (Fetch Active DERControlList)
    Server-->>Client: 200 OK (ActiveDERControl detailing Volt-Var & active power settings)

    Note over Client: [CORE-021] Apply randomizeStart / randomizeDuration values
    Note over Client: [BASIC-021] Priority Check: SP (Service Point) level supersedes SY (System) level
    Operator-->>Client: Read local bus voltage magnitude (pu on 0.24 kV secondary base)
    Note over Client: Evaluate CurveType=11 & clamp |Q| <= sqrt(S_rated^2 - P^2)
    Client->>Operator: Set Generator.{der}.kW and Generator.{der}.kvar (-absorb / +inject)
    Note over Operator: Single-threaded OpenDSS Solution.Solve() regulates feeder pu profile
```

---

## 4. Verify

In the Verification phase, the client reports `Response` execution states, updates inverter `DERStatus`, logs out-of-bounds ANSI C84.1 voltage alarms, and uploads `Wh`, `VARh`, and bus `V` readings via `POST /mup/{mup_id}/mr`.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"

    Note over Client: [CORE-022] / [BASIC-017] Response State Reporting
    Client->>Server: POST /rsps/1/rsp (Post Status = 1 [Received])
    Server-->>Client: 201 Created

    Note over Client: Event starts executing (Volt-Var regulation active)
    Client->>Server: POST /rsps/1/rsp (Post Status = 2 [Started])
    Server-->>Client: 201 Created

    Note over Client: [BASIC-028] Inverter Status Update
    Client->>Server: PUT /der/1/ders (Periodically report device/inverter status)
    Server-->>Client: 204 No Content

    Note over Client: [BASIC-027] Alarm Logging (If local bus voltage exceeds ANSI C84.1 bounds)
    Client->>Server: POST /edev/{sfdi}/lel (POST LogEvent for out-of-bounds voltage alert)
    Server-->>Client: 201 Created

    Note over Client: [BASIC-029] Post interval Wh (Uom=72), VARh (Uom=73), and V (Uom=29) readings
    Client->>Server: POST /mup/{mup_id}/mr (MirrorMeterReadingList XML with FlowDirection)
    Server-->>Client: 201 Created

    Note over Client: Event completes execution
    Client->>Server: POST /rsps/1/rsp (Post Status = 3 [Completed])
    Server-->>Client: 201 Created
```

---

## 5. Settlement

In the Settlement phase, `egot-server` evaluates `MUP` active/reactive support telemetry against the active `TariffProfile` service rate and persists settled credits to `Bill` and `PPY` for client readback over mTLS.

> [!NOTE]
> Voltage Management verification packages three synchronized `MirrorMeterReading` channels per interval:
> - **Active Energy (`Wh`, `Uom=72`)** and **Reactive Energy (`VARh`, `Uom=73`)** with explicit IEC 61968-9 `FlowDirection` (`19` Reverse injection / `1` Forward absorption).
> - **Local Bus Voltage (`V`, `Uom=29`)** scaled against the DER's secondary nominal base (`0.24 kV`), enabling audit correlation between observed voltage excursions and delivered reactive support.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Operator->>Server: POST /operator/settlement (Reconcile verified delivery & Volt-Var support)
    Note over Server: Read TariffProfile (/tp/1/rc/1/tti/1/cti) service rate
    Note over Server: Reconcile MUP Wh / VARh / V readings against scheduled DERControl
    Note over Server: Persist CustomerAccount Bill (/bill/{sfdi}/...) & Prepayment (/ppy/{sfdi}/ab)
    Server-->>Operator: 200 OK (Per-DER settlement records & credit hrefs)

    Client->>Server: GET /tp/1/rc/1/tti/1/cti (Inspect active TariffProfile service rate)
    Server-->>Client: 200 OK (ConsumptionTariffIntervalList)

    Client->>Server: GET /bill/{sfdi}/ca/1/actbp (Fetch active BillingPeriod settled credit)
    Server-->>Client: 200 OK (BillingPeriodList with billToDate credit)

    Client->>Server: GET /bill/{sfdi}/ca/1/ver (Fetch verified historical BillingReadingSet)
    Server-->>Client: 200 OK (BillingReadingSetList)

    Client->>Server: GET /ppy/{sfdi}/ab (Fetch Prepayment AccountBalance credit)
    Server-->>Client: 200 OK (AccountBalance with availableCredit)
```
