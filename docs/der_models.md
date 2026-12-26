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

## 5. Cycle-Based Deferrable Appliances (`appliance`)

Residential wet/dry cycle appliances (clothes washers, electric dryers, dishwashers) follow a discrete multi-stage power vector $\mathbf{p}_{cycle} = [p_0, p_1, \dots, p_{L-1}]$ ($\text{kW}$) with stage index $c(t) \in \{0, \dots, L\}$:

$$E_{rem}(t) = \sum_{k = c(t)}^{L-1} p_k\,\Delta t_h, \qquad D_{rem}(t) = (L - c(t))\,\Delta t$$

- **IEEE 2030.5 Mapping:** The appliance submits an exact cycle-stage `FlowReservationRequest` with `powerRequested` $= -p_{c(t)}$, `energyRequested` $= -E_{rem}(t)$, and `durationRequested` $= D_{rem}(t)$—never padding bids with artificial energy. During unapproved slots or active DR load-shed events, stage execution pauses ($P(t) = 0$, $c(t+\Delta t) = c(t)$) and resumes cleanly when scheduled.

---

## 6. Default Residential Parameter Summary

| `der_type` | Key Parameters & Defaults | IEEE 2030.5 Primary Resources |
|---|---|---|
| `water_heater` | $P_{rated}=4.5\;\text{kW}$, $\text{COP}=0.98$, $R=12.0\;^\circ\text{C}/\text{kW}$, $C=0.22\;\text{kWh}/^\circ\text{C}$, $[T_{min},T_{max}]=[49,54]\;^\circ\text{C}$, $T_{amb}=20\;^\circ\text{C}$ | `/edev/{id}/lsl`, `/dr/1/actedc`, `/frq`, `/mup/{id}/mr` |
| `hvac` | $P_{rated}=3.5\;\text{kW}$, $\text{COP}=3.2$, $R=2.2\;^\circ\text{C}/\text{kW}$, $C=1.8\;\text{kWh}/^\circ\text{C}$, $[T_{min},T_{max}]=[21.5,23.5]\;^\circ\text{C}$, $T_{amb,0}=32\;^\circ\text{C}$ | `/edev/{id}/lsl`, `/dr/1/actedc`, `/frq`, `/mup/{id}/mr` |
| `battery` | $P_{rated}=5.0\;\text{kW}$, $E_{cap}=13.5\;\text{kWh}$, $\text{SoC}_{0}=0.55$, $[\text{SoC}_{min},\text{SoC}_{max}]=[0.15,0.90]$, $\eta_c=\eta_d=0.95$ | `/frq`, `/frp`, `/derp/1/actderc`, `/mup/{id}/mr`, `/bill`, `/ppy` |
| `pv` | $P_{rated}=6.0\;\text{kW}$, $S_{rated}=6.6\;\text{kVA}$, $h_{rise}=6.0$, $h_{set}=18.5$, $\alpha=1.3$ | `/derp/1/dc` (`CurveType=11`), `/frq`, `/derp/1/actderc`, `/mup/{id}/mr` |
| `appliance` | $\mathbf{p}_{cycle}=[0.48, 2.40, 2.04, 0.72]\;\text{kW}$ ($L=4$ stages) | `/frq`, `/frp`, `/dr/1/actedc`, `/mup/{id}/mr` |

All parameters can be overridden per DER inside the topology JSON (`model_params: {...}` or top-level DER entry fields).

---

## 7. References

1. D. P. Chassin, K. Schneider, and C. Gerkensmeyer, "GridLAB-D: An open-source power systems modeling and simulation environment," in *Proc. IEEE/PES Transmission and Distribution Conf. Expo.*, Chicago, IL, USA, Apr. 2008, pp. 1–5.
2. N. Lu, "An evaluation of the HVAC load potential for providing load balancing service," *IEEE Trans. Smart Grid*, vol. 3, no. 3, pp. 1263–1270, Sep. 2012.
3. J. L. Mathieu, S. Koch, and D. S. Callaway, "State estimation and control of electric loads to manage real-time energy imbalance," *IEEE Trans. Power Syst.*, vol. 28, no. 1, pp. 430–440, Feb. 2013.
4. *IEEE Standard for Interconnection and Interoperability of Distributed Energy Resources with Associated Electric Power Systems Interfaces*, IEEE Std 1547-2018, Apr. 2018.
5. *IEEE Standard for Smart Energy Profile Application Protocol*, IEEE Std 2030.5-2018, Oct. 2018.
6. Common Smart Inverter Profile (CSIP), *IEEE 2030.5 Implementation Guide for Smart Inverters*, SunSpec Alliance, v2.1, 2018.
