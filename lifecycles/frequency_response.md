# ESI Lifecycle Sequence Diagrams: Frequency Response

This document covers the client/server interactions and sequence diagrams for the **Frequency Response** grid service (Frequency-Watt `CurveType=14` active power droop configuration and reporting) across all 5 ESI lifecycle phases on the unified `egot-server` mTLS architecture, aligned with IEEE 2030.5 CSIP test procedures.

> [!NOTE]
> Quasi-static steady-state OpenDSS power-flow runs configure and read `CurveType=14` (Frequency-Watt) over `egot-server`'s `DER`/`DERProgram`/`DERCurve` routes without synthesizing transient sub-cycle EMT frequency sweeps.

---

## 1. Registration

During Registration, each DER client establishes a direct TLS 1.2+ mTLS session with `egot-server`, discovers capabilities, synchronizes time, registers its `EndDevice` and `MirrorUsagePoint`, and discovers assigned `DERProgram` instances.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"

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

    Client->>Server: POST /mup (Register MirrorUsagePoint for verification telemetry)
    Server-->>Client: 201 Created (Location: /mup/{mup_id})
```

---

## 2. Scheduling

In the Scheduling phase, the client polls or subscribes to `DERProgram`, `DefaultDERControl`, and `DERCurve` (`CurveType=14` Frequency-Watt) resources hosted directly on `egot-server`.

### Option A: Polling Interaction
```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"

    Note over Client: [CORE-003] Client polls at interval defined by pollRate (e.g. 900s)
    Client->>Server: GET /derp/1 (Fetch target DERProgram details)
    Server-->>Client: 200 OK (DERProgram detailing DefaultDERControl & DERCurve links)

    Client->>Server: GET /derp/1/dderc (Fetch DefaultDERControl)
    Note over Server: [CORE-012] Provide DefaultDERControl linking active droop curves
    Server-->>Client: 200 OK (DefaultDERControl)

    Client->>Server: GET /derp/1/dc/456 (Fetch Frequency-Watt DERCurve)
    Note over Server: [CORE-012] Provide DERCurve: CurveType=14 (Frequency-Watt) & CurveData points
    Server-->>Client: 200 OK (DERCurve mapping Hz to % Max active power)

    Client->>Server: GET /derp/1/derc (Query scheduled DERControlList)
    Server-->>Client: 200 OK (DERControlList showing scheduled opModFreqWatt activations)
```

### Option B: Subscription/Notification
```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Client->>Server: POST /ntfy (Subscribe to DERControlList changes)
    Server-->>Client: 201 Created (Location: /ntfy/sub/5)

    Note over Operator, Server: [CORE-018] / [CORE-019] Updated Frequency-Watt DERControl scheduled by Operator
    Operator->>Server: POST /derp/1/derc (Schedule DERControl with opModFreqWatt)
    Server->>Client: POST /client/notification (Push updated DERControlList Notification)
    Client-->>Server: 204 No Content
```

---

## 3. Operation

During the Operation phase, the client fetches `/derp/1/actderc`, applies randomization and priority checks, arms its local autonomous Frequency-Watt curve (`CurveType=14`), and modulates active power locally whenever grid frequency deviates outside the deadband.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"

    Client->>Server: GET /derp/1/actderc (Fetch Active DERControlList)
    Server-->>Client: 200 OK (ActiveDERControl referencing Frequency-Watt DERCurve)

    Note over Client: [CORE-021] Apply randomizeStart / randomizeDuration values
    Note over Client: [BASIC-021] Priority Check: SP (Service Point) level supersedes SY (System) level
    Note over Client: Sense local grid frequency (e.g. 59.95 Hz)
    Note over Client: Interpolate active power adjustment from DERCurve (CurveType=14)
    Note over Client: Modulate active power output (kW injection/reduction) within physical headroom
```

---

## 4. Verify

In the Verification phase, the client posts `Response` lifecycle states, updates `DERStatus`, logs out-of-bounds frequency alarms, and submits `MirrorMeterReading` (`Wh`) telemetry over mTLS.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"

    Note over Client: [CORE-022] / [BASIC-017] Response State Reporting
    Client->>Server: POST /rsps/1/rsp (Post Status = 1 [Received])
    Server-->>Client: 201 Created

    Note over Client: Event starts executing (Frequency-Watt mode armed)
    Client->>Server: POST /rsps/1/rsp (Post Status = 2 [Started])
    Server-->>Client: 201 Created

    Note over Client: [BASIC-028] Inverter Status Update
    Client->>Server: PUT /der/1/ders (Periodically report device/inverter status)
    Server-->>Client: 204 No Content

    Note over Client: [BASIC-027] Alarm Logging (If frequency deviation exceeds limits)
    Client->>Server: POST /edev/{sfdi}/lel (POST LogEvent for out-of-bounds frequency alert)
    Server-->>Client: 201 Created

    Note over Client: [BASIC-029] Post cumulative/interval Wh readings with FlowDirection
    Client->>Server: POST /mup/{mup_id}/mr (MirrorMeterReadingList XML)
    Server-->>Client: 201 Created

    Note over Client: Event completes execution
    Client->>Server: POST /rsps/1/rsp (Post Status = 3 [Completed])
    Server-->>Client: 201 Created
```

---

## 5. Settlement

In the Settlement phase, `egot-server` evaluates `MUP`-verified active energy support against the active `TariffProfile` rate and updates `Bill` and `PPY` credit resources for client retrieval over mTLS.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Operator->>Server: POST /operator/settlement (Reconcile verified frequency-support energy)
    Note over Server: Read TariffProfile (/tp/1/rc/1/tti/1/cti) service rate
    Note over Server: Reconcile MUP verified Wh against active DERControl window
    Note over Server: Persist CustomerAccount Bill (/bill/{sfdi}/...) & Prepayment (/ppy/{sfdi}/ab)
    Server-->>Operator: 200 OK (Per-DER settlement summary)

    Client->>Server: GET /tp/1/rc/1/tti/1/cti (Inspect active TariffProfile rate)
    Server-->>Client: 200 OK (ConsumptionTariffIntervalList)

    Client->>Server: GET /bill/{sfdi}/ca/1/actbp (Fetch active BillingPeriod settled credit)
    Server-->>Client: 200 OK (BillingPeriodList with billToDate credit)

    Client->>Server: GET /bill/{sfdi}/ca/1/ver (Fetch verified historical BillingReadingSet)
    Server-->>Client: 200 OK (BillingReadingSetList)

    Client->>Server: GET /ppy/{sfdi}/ab (Fetch Prepayment AccountBalance credit)
    Server-->>Client: 200 OK (AccountBalance with availableCredit)
```
