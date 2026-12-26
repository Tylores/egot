# ESI Lifecycle Sequence Diagrams: Reserve Capacity

This document covers the client/server interactions and sequence diagrams for the **Reserve Capacity** grid service (capacity reservation / spinning and non-spinning reserves combining `EDevice` `/lsl`, `DR`, and `FlowReservation`) across all 5 ESI lifecycle phases on the unified `egot-server` mTLS architecture, aligned with IEEE 2030.5 CSIP test procedures.

---

## 1. Registration

During Registration, each DER client establishes a direct TLS 1.2+ mTLS session with `egot-server`, synchronizes time, registers its `EndDevice`, reports initial `LoadShedAvailability` (`/lsl`), and registers its `MirrorUsagePoint`.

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

    Client->>Server: POST /edev/{sfdi}/lsl (Advertise physical LoadShedAvailability headroom)
    Server-->>Client: 201 Created

    Client->>Server: GET /edev/{sfdi}/der (Discover associated DER instances)
    Note over Server: [CORE-009] Retrieve DER capability registration links
    Server-->>Client: 200 OK (DERList)

    Client->>Server: POST /mup (Register MirrorUsagePoint for reserve verification)
    Server-->>Client: 201 Created (Location: /mup/{mup_id})
```

---

## 2. Scheduling

In the Scheduling phase, each DER dynamically refreshes `/edev/{sfdi}/lsl` from its remaining thermal/SoC/cycle headroom, `POST /operator/dr` dispatches feeder-aware `EndDeviceControl` reserve windows, and DERs post matching `FlowReservationRequest` bids scheduled via `POST /operator/schedule`.

### Option A: Polling Interaction
```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Client->>Server: POST /edev/{sfdi}/lsl (Update dynamic sheddablePower & availabilityDuration)
    Server-->>Client: 201 Created

    Operator->>Server: POST /operator/dr (Dispatch reserve EndDeviceControls within FeederTopology)
    Server-->>Operator: 200 OK (DR scheduled_count)

    Client->>Server: POST /edev/{sfdi}/frq (Create reserve FlowReservationRequest overlapping DR window)
    Note over Server: [CORE-009] Verify PowerRequested <= SheddablePower & active DR window overlap
    Server-->>Client: 201 Created (Location: /frq/{mrid})

    Operator->>Server: POST /operator/schedule (Allocate reserve FlowReservationResponses)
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

    Client->>Server: POST /ntfy (Subscribe to FlowReservationResponse & DR EndDeviceControl changes)
    Server-->>Client: 201 Created (Location: /ntfy/sub/9)

    Note over Operator, Server: [CORE-018] / [CORE-019] Emergency reserve capacity block dispatched by Operator
    Operator->>Server: POST /operator/dr & POST /operator/schedule
    Server->>Client: POST /client/notification (Push updated FlowReservationResponse / EndDeviceControl)
    Client-->>Server: 204 No Content
```

---

## 3. Operation

During the Operation phase, the DER client fetches active `DERControl` and `EndDeviceControl` dispatches, applies randomization and priority checks, holds or delivers reserved headroom (with physical thermal safety / SoC clamping and post-DR thermal rebound tracking), and OpenDSS solves feeder power flow.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Client->>Server: GET /derp/1/actderc (Fetch Active DERControlList)
    Server-->>Client: 200 OK (ActiveDERControl detailing reserve dispatch setpoint)

    Client->>Server: GET /dr/1/actedc (Fetch Active EndDeviceControlList)
    Server-->>Client: 200 OK (ActiveEndDeviceControl reserve event)

    Note over Client: [CORE-021] Apply randomizeStart / randomizeDuration values
    Note over Client: [BASIC-021] Priority Check: SP (Service Point) level supersedes SY (System) level
    Note over Client: Deliver reserve headroom / curtailment within BESS SoC or ETP comfort bounds
    Client->>Operator: Apply delivered reserve power (Generator.{der}.kW) to feeder bus
    Note over Operator: OpenDSS Solution.Solve() computes reserve voltage support & loss delta
```

---

## 4. Verify

In the Verification phase, the client reports response state transitions, logs low-reserve alarms if physical headroom approaches depletion, and uploads verified `MUP` energy/voltage telemetry.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"

    Note over Client: [CORE-022] / [BASIC-017] Response State Reporting
    Client->>Server: POST /rsps/1/rsp (Post Status = 1 [Received])
    Server-->>Client: 201 Created

    Note over Client: Event starts executing (Standby / dispatched reserve is active)
    Client->>Server: POST /rsps/1/rsp (Post Status = 2 [Started])
    Server-->>Client: 201 Created

    Note over Client: [BASIC-028] Inverter Status Update
    Client->>Server: PUT /der/1/ders (Periodically report device/inverter status)
    Server-->>Client: 204 No Content

    Note over Client: [BASIC-027] Alarm Logging (If SoC or thermal headroom drops below reserve limit)
    Client->>Server: POST /edev/{sfdi}/lel (POST LogEvent for low-reserve capacity alert)
    Server-->>Client: 201 Created

    Note over Client: [BASIC-029] Post interval Wh, VARh, and V readings with FlowDirection
    Client->>Server: POST /mup/{mup_id}/mr (MirrorMeterReadingList XML)
    Server-->>Client: 201 Created

    Note over Client: Event completes execution
    Client->>Server: POST /rsps/1/rsp (Post Status = 3 [Completed])
    Server-->>Client: 201 Created
```

---

## 5. Settlement

In the Settlement phase, `egot-server` reconciles `MUP`-verified reserve delivery against the reservation commitment using `TariffProfile` and persists settled credits to `Bill` and `PPY` for client retrieval over mTLS.

```mermaid
sequenceDiagram
    autonumber
    participant Client as "End Device / DER Client"
    participant Server as "egot-server (mTLS :8443)"
    participant Operator as "Operator / OpenDSS"

    Operator->>Server: POST /operator/settlement (Reconcile reserve delivery against commitment)
    Note over Server: Read TariffProfile (/tp/1/rc/1/tti/1/cti) service rate
    Note over Server: Reconcile MUP verified Wh vs. reserved FlowReservationResponse / EndDeviceControl
    Note over Server: Persist CustomerAccount Bill (/bill/{sfdi}/...) & Prepayment (/ppy/{sfdi}/ab)
    Server-->>Operator: 200 OK (Per-DER reserve settlement summary)

    Client->>Server: GET /tp/1/rc/1/tti/1/cti (Inspect active TariffProfile rate)
    Server-->>Client: 200 OK (ConsumptionTariffIntervalList)

    Client->>Server: GET /bill/{sfdi}/ca/1/actbp (Fetch active BillingPeriod settled credit)
    Server-->>Client: 200 OK (BillingPeriodList with billToDate credit)

    Client->>Server: GET /bill/{sfdi}/ca/1/ver (Fetch verified historical BillingReadingSet)
    Server-->>Client: 200 OK (BillingReadingSetList)

    Client->>Server: GET /ppy/{sfdi}/ab (Fetch Prepayment AccountBalance credit)
    Server-->>Client: 200 OK (AccountBalance with availableCredit)
```
