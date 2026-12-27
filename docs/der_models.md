# Physics-Based Residential DER Models & IEEE 2030.5 ESI Mappings

This document specifies the discrete-time physical state equations, parameter defaults, sign conventions, and IEEE Std 2030.5-2018 Energy Services Interface (ESI) protocol mappings implemented in [`scripts/der_models.py`](../scripts/der_models.py) and coupled to OpenDSS in [`scripts/egot_sim.py`](../scripts/egot_sim.py).

---

## 1. Unified Sign Convention & ESI Privacy Boundary

Across OpenDSS, `scripts/der_models.py`, `scripts/egot_sim.py`, and `internal/operator`:

| Physical Quantity | Sign Convention | IEEE 2030.5 `MUP` Representation |
|---|---|---|
| Active Power Injection / Generation | $P > 0\;\text{kW}$ | `FlowDirection = 19` (Reverse), `Uom = 72` (`Wh`), `value >= 0` |
| Active Power Load / Absorption | $P < 0\;\text{kW}$ | `FlowDirection = 1` (Forward), `Uom = 72` (`Wh`), `value >= 0` |
| Capacitive Reactive Injection | $Q > 0\;\text{kvar}$ | `FlowDirection = 19` (Reverse), `Uom = 73` (`varh`), `value >= 0` |
| Inductive Reactive Absorption | $Q < 0\;\text{kvar}$ | `FlowDirection = 1` (Forward), `Uom = 73` (`varh`), `value >= 0` |

**ESI Boundary Principle:** Internal physical state variables—indoor/tank temperature $T_{in}(t)$, battery state of charge $\text{SoC}(t)$, plane-of-array solar irradiance $G(t)$, and appliance cycle stage $c(t)$—remain **strictly behind the meter**. Devices translate their local physical state into abstract IEEE 2030.5 capability envelopes (`FlowReservationRequest` and `LoadShedAvailability`).

---

## 2. Thermostatically Controlled Loads (`water_heater`, `hvac`)

### 2.1 First-Order Equivalent Thermal Parameter (ETP) Dynamics

Thermostatically controlled loads (electric tank water heaters and residential split-system HVAC units) are modeled via a 1st-order Equivalent Thermal Parameter (ETP) differential equation discretized over step $\Delta t$ (with $\Delta t_h = \Delta t / 3600\;\text{h}$):

$$T_{in}(t + \Delta t) = T_{in}(t) + \frac{\Delta t_h}{C}\left(\frac{T_{amb}(t) - T_{in}(t)}{R} + Q_{mode}(t)\right)$$

Equivalently, with $\Delta t$ in seconds and $C_{\text{kJ}} = 3600\,C$:

$$T_{in}(t + \Delta t) = T_{in}(t) + \frac{\Delta t}{C_{\text{kJ}}}\left(\frac{T_{amb}(t) - T_{in}(t)}{R} + Q_{mode}(t)\right)$$

where thermal power transfer $Q_{mode}(t)$ ($\text{kW}_{th}$) for electrical duty ratio $u(t) \in [0, 1]$ and electrical load $P_{elec}(t) = u(t)\,P_{rated}$ is:

$$Q_{mode}(t) = \begin{cases} +\text{COP}\cdot u(t)\,P_{rated} - Q_{draw}(t), & \text{heating mode (\texttt{water\_heater})} \\ -\text{COP}\cdot u(t)\,P_{rated}, & \text{cooling mode (\texttt{hvac})} \end{cases}$$

### 2.2 Hysteresis Deadband, Sheddable Headroom & Post-DR Rebound

Without external curtailment, the local thermostat follows a hysteresis deadband $[T_{min}, T_{max}]$:

- **Heating (`water_heater`):** Latches ON ($u=1$) when $T_{in}(t) \le T_{min}$ and OFF ($u=0$) when $T_{in}(t) \ge T_{max}$.
- **Cooling (`hvac`):** Latches ON ($u=1$) when $T_{in}(t) \ge T_{max}$ and OFF ($u=0$) when $T_{in}(t) \le T_{min}$.

Available load-shed duration $\tau_{shed}(t)$ before hitting the comfort boundary while OFF ($u=0$) is computed dynamically at each step:

$$\tau_{shed}(t) = \begin{cases} \max\!\left(0,\; \dfrac{(T_{in}(t) - T_{min})\,C}{(T_{in}(t) - T_{amb}(t))/R + Q_{draw}(t)}\right) \cdot 3600, & \text{heating} \\[10pt] \max\!\left(0,\; \dfrac{(T_{max} - T_{in}(t))\,C}{(T_{amb}(t) - T_{in}(t))/R}\right) \cdot 3600, & \text{cooling} \end{cases}$$

- **IEEE 2030.5 Mapping:** $\tau_{shed}(t)$ populates `LoadShedAvailability.availabilityDuration` and `sheddablePower` on `POST /edev/{id}/lsl`, while pre-heating/pre-cooling capacity $\tau_{on}(t)$ bounds `FlowReservationRequest.durationRequested` and `energyRequested`.
- **Post-DR Thermal Rebound:** During a Demand Response shed event (`EndDeviceControl` on `/dr/1/actedc`), $u(t)$ is forced to $0$ (unless an emergency comfort safety bound is reached), causing $T_{in}(t)$ across participating TCLs to drift toward the comfort edge ($T_{min}$ for water heaters, $T_{max}$ for cooling HVAC). Upon event release, synchronized devices cross the deadband threshold and latch ON simultaneously (`rebound_active = true`), reproducing realistic cold-load pickup / post-DR rebound peaks.

### 2.3 Stochastic Hot-Water Draw Coupling (`dhw-event-gen`)

When a house enables `dhw_profile` in the topology JSON, [`scripts/dhw_coupling.py`](../scripts/dhw_coupling.py) generates one coherent household event schedule via [`Tylores/dhw-event-gen`](https://github.com/Tylores/dhw-event-gen) (NREL / Building America stochastic shower, sink, bath, clothes-washer, and dishwasher draw distributions) cached per `(house_id, seed)` and resampled via `resample_schedule_to_timeseries(result, timestep_sec=dt)` to obtain per-step hot-water draw volume $V_{\text{hot}}(t)$ ($\text{gal}$) and mains inlet water temperature $T_{\text{mains}}(t)$.

In `WaterHeaterModel`, physical draw heat removal $Q_{\text{draw}}(t)$ ($\text{kW}_{\text{th}} \equiv \text{kJ/s}$) is evaluated dynamically at every step:

$$Q_{\text{draw}}(t) = \frac{\rho \, c_p \, V_{\text{hot}}(t) \, \max\!\left(0,\; T_{\text{tank}}(t) - T_{\text{mains}}(t)\right)}{\Delta t}$$

with water mass density $\rho = 3.78541\;\text{kg/gal}$, specific heat $c_p = 4.186\;\text{kJ/(kg}\cdot\text{K)}$, $T_{\text{tank}}(t) \equiv T_{in}(t)$ ($^\circ\text{C}$), $T_{\text{mains}}(t) = \frac{5}{9}(T_{\text{mains},^\circ\text{F}}(t) - 32)$ ($^\circ\text{C}$), and step duration $\Delta t$ ($\text{s}$). Subtracting $Q_{\text{draw}}(t)$ inside $Q_{mode}(t)$ cools the tank during every shower, sink, bath, washer, and dishwasher draw, drives realistic resistance-element reheating, and dynamically reshapes $\tau_{shed}(t)$ on `/edev/{id}/lsl`.

---

## 3. Battery Energy Storage System (`battery`)

### 3.1 State-of-Charge (SoC) Dynamics

With usable energy capacity $E_{cap}$ ($\text{kWh}$), charge/discharge efficiencies $\eta_c, \eta_d \in (0, 1]$, and grid-side active power $P(t)$ ($P > 0$ discharging to grid, $P < 0$ charging from grid):

$$\text{SoC}(t + \Delta t) = \begin{cases} \text{SoC}(t) - \dfrac{P(t)\,\Delta t_h}{\eta_d\,E_{cap}}, & P(t) \ge 0 \\[10pt] \text{SoC}(t) + \dfrac{\eta_c\,|P(t)|\,\Delta t_h}{E_{cap}}, & P(t) < 0 \end{cases}$$

### 3.2 Dynamic `FlowReservation` Power & Energy Clamping

At every step, feasible active power is bounded by both inverter nameplate $P_{rated}$ and remaining energy headroom within $[\text{SoC}_{min}, \text{SoC}_{max}]$:

$$P_{max,dis}(t) = \min\!\left(P_{rated},\; \frac{\max(0,\;\text{SoC}(t) - \text{SoC}_{min})\,E_{cap}\,\eta_d}{\Delta t_h}\right)$$

$$P_{max,chg}(t) = \min\!\left(P_{rated},\; \frac{\max(0,\;\text{SoC}_{max} - \text{SoC}(t))\,E_{cap}}{\eta_c\,\Delta t_h}\right)$$

Both `FlowReservationRequest` (`powerRequested`, `energyRequested`, `durationRequested`) and Operation-phase `DERControl` tracking clamp $P(t) \in [-P_{max,chg}(t), +P_{max,dis}(t)]$, preventing non-physical over-discharge or over-charge.

---

## 4. Solar PV Smart Inverter (`pv`)

### 4.1 Simulated-Clock Irradiance Profile

Available DC-coupled AC active power $P_{avail}(t)$ is driven by the simulated server clock hour $h \in [0, 24)$ (`/tm` / `/operator/clock`) between sunrise $h_{rise}$ and sunset $h_{set}$:

$$P_{avail}(t) = \begin{cases} P_{rated}\,c_{cloud}\,\sin^{\alpha}\!\left(\pi\,\dfrac{h - h_{rise}}{h_{set} - h_{rise}}\right), & h_{rise} < h < h_{set} \\[8pt] 0, & \text{otherwise} \end{cases}$$

### 4.2 Apparent Power Circle Constraint (`Volt-Var` `CurveType=11`)

Per IEEE Std 1547-2018 Category B smart inverter capability, reactive power dispatch $Q(t)$ evaluated from the IEEE 2030.5 `DERCurve` (`CurveType=11`) at local OpenDSS bus voltage $V_{pu}(t)$ is constrained by inverter apparent power rating $S_{rated}$ ($\text{kVA}$):

$$|Q(t)| \le Q_{max}(t) = \sqrt{\max\!\left(0,\; S_{rated}^2 - P(t)^2\right)}$$

---

## 5. Cycle-Based Deferrable Appliances (`appliance`: `cw`, `dw`, `dryer`)

Residential wet/dry cycle appliances (`ApplianceModel` — clothes washers `cw`, dishwashers `dw`, and electric clothes dryers `dryer`) follow a discrete multi-stage power vector $\mathbf{p}_{cycle} = [p_0, p_1, \dots, p_{L-1}]$ ($\text{kW}$) with stage index $c(t) \in \{0, \dots, L\}$:

$$E_{rem}(t) = \sum_{k = c(t)}^{L-1} p_k\,\Delta t_h, \qquad D_{rem}(t) = (L - c(t))\,\Delta t$$

- **Shared Household Event Alignment:** When grouped under a `house_id` with `dhw_profile.enabled = true`, `extract_appliance_start_times(result)` feeds the exact generated start steps for `cw`, `dw`, and derived `dryer` cycles (lagging `cw` completion by `dryer_delay_min`) into each corresponding `ApplianceModel`, ensuring hot-water tank draws and electric appliance cycles remain physically synchronized within each house.
- **IEEE 2030.5 Mapping:** Once triggered, the appliance submits an exact cycle-stage `FlowReservationRequest` with `powerRequested` $= -p_{c(t)}$, `energyRequested` $= -E_{rem}(t)$, and `durationRequested` $= D_{rem}(t)$—never padding bids with artificial energy. During unapproved slots or active DR load-shed events, stage execution pauses ($P(t) = 0$, $c(t+\Delta t) = c(t)$) and shifts cleanly to later approved intervals.

---

## 6. Option B — Disaggregated Base Load in OpenDSS (Zero CSV Mutation)

To prevent double-counting controllable water-heater and wet/dry appliance consumption against aggregate SMART-DS residential `LoadShape` profiles—without ever modifying source `.csv` or `.dss` files on disk—`egot_sim.py` implements **Option B (Disaggregated Base Load)**:

1. **Uncoordinated Shadow Pass:** Before stepping OpenDSS, each house with `dhw_profile.enabled = true` steps shadow instances of its controllable DHW/appliance DERs (`water_heater`, `cw`, `dw`, `dryer`) without external curtailment to obtain aggregate uncoordinated consumption $P_{\text{der,uncoord}}(t) \ge 0\;\text{kW}$.
2. **In-Memory OpenDSS Base-Load Subtraction:** At each step $t$, for every house mapped to an existing circuit load `Load.<load_name>` with original scheduled load $P_{\text{orig}}(t)$:
   $$P_{\text{load,disagg}}(t) = \max\!\left(0,\; P_{\text{orig}}(t) - P_{\text{der,uncoord}}(t)\right)$$
   Any step where $P_{\text{der,uncoord}}(t) > P_{\text{orig}}(t)$ is clamped at $0\;\text{kW}$ and recorded in `disaggregation.clamp_warnings`.
3. **Full Physical DER Actuation:** Each controllable DER applies its full signed physical consumption $P_{\text{actual}}(t) = -P_{\text{elec}}(t) \le 0\;\text{kW}$ to `Generator.<der>.kW` in **both** `baseline` and Grid Service runs, so net bus load in `baseline` equals $P_{\text{orig}}(t)$ (modulo clamping) while load shifting or DR shedding produces exact physical feeder relief and rebound.

---

## 7. Default Residential Parameter Summary

| `der_type` / `appliance_role` | Key Parameters & Defaults | IEEE 2030.5 Primary Resources |
|---|---|---|
| `water_heater` | $P_{rated}=4.5\;\text{kW}$, $\text{COP}=0.98$, $R=12.0\;^\circ\text{C}/\text{kW}$, $C=0.22\;\text{kWh}/^\circ\text{C}$, $[T_{min},T_{max}]=[49,54]\;^\circ\text{C}$ (or `tank_temp_f`), $Q_{\text{draw}}(t)$ from `dhw-event-gen` | `/edev/{id}/lsl`, `/dr/1/actedc`, `/frq`, `/mup/{id}/mr` |
| `hvac` | $P_{rated}=3.5\;\text{kW}$, $\text{COP}=3.2$, $R=2.2\;^\circ\text{C}/\text{kW}$, $C=1.8\;\text{kWh}/^\circ\text{C}$, $[T_{min},T_{max}]=[21.5,23.5]\;^\circ\text{C}$, $T_{amb,0}=32\;^\circ\text{C}$ | `/edev/{id}/lsl`, `/dr/1/actedc`, `/frq`, `/mup/{id}/mr` |
| `battery` | $P_{rated}=5.0\;\text{kW}$, $E_{cap}=13.5\;\text{kWh}$, $\text{SoC}_{0}=0.55$, $[\text{SoC}_{min},\text{SoC}_{max}]=[0.15,0.90]$, $\eta_c=\eta_d=0.95$ | `/frq`, `/frp`, `/derp/1/actderc`, `/mup/{id}/mr`, `/bill`, `/ppy` |
| `pv` | $P_{rated}=6.0\;\text{kW}$, $S_{rated}=6.6\;\text{kVA}$, $h_{rise}=6.0$, $h_{set}=18.5$, $\alpha=1.3$ | `/derp/1/dc` (`CurveType=11`), `/frq`, `/derp/1/actderc`, `/mup/{id}/mr` |
| `appliance` (`cw`, `dw`, `dryer`) | `cw`: $0.8\;\text{kW}$ peak (~30m); `dw`: $1.2\;\text{kW}$ peak (~55m); `dryer`: $4.5\;\text{kW}$ peak (`dryer_duration_min=45m`) | `/frq`, `/frp`, `/dr/1/actedc`, `/mup/{id}/mr` |

All parameters can be overridden per DER inside the topology JSON (`model_params: {...}` or top-level DER entry fields).

---

## 8. References

1. D. P. Chassin, K. Schneider, and C. Gerkensmeyer, "GridLAB-D: An open-source power systems modeling and simulation environment," in *Proc. IEEE/PES Transmission and Distribution Conf. Expo.*, Chicago, IL, USA, Apr. 2008, pp. 1–5.
2. N. Lu, "An evaluation of the HVAC load potential for providing load balancing service," *IEEE Trans. Smart Grid*, vol. 3, no. 3, pp. 1263–1270, Sep. 2012.
3. J. L. Mathieu, S. Koch, and D. S. Callaway, "State estimation and control of electric loads to manage real-time energy imbalance," *IEEE Trans. Power Syst.*, vol. 28, no. 1, pp. 430–440, Feb. 2013.
4. R. Hendron, J. Burch, and G. Barker, *Tool for Generating Realistic Residential Hot Water Event Schedules*, National Renewable Energy Laboratory (NREL), Golden, CO, USA, Tech. Rep. NREL/CP-550-47685 (Building America DHW Event Schedule Generator; Python port: `Tylores/dhw-event-gen`), 2010.
5. *IEEE Standard for Interconnection and Interoperability of Distributed Energy Resources with Associated Electric Power Systems Interfaces*, IEEE Std 1547-2018, Apr. 2018.
6. *IEEE Standard for Smart Energy Profile Application Protocol*, IEEE Std 2030.5-2018, Oct. 2018.
7. Common Smart Inverter Profile (CSIP), *IEEE 2030.5 Implementation Guide for Smart Inverters*, SunSpec Alliance, v2.1, 2018.

