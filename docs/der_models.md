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

Internal physical state variables—indoor/tank temperature $T_{in}(t)$, battery state of charge $\text{SoC}(t)$, plane-of-array solar irradiance $G(t)$, and appliance cycle stage $c(t)$—remain behind the meter. Devices translate their local physical state into abstract IEEE 2030.5 capability envelopes (`FlowReservationRequest` and `LoadShedAvailability`).

---

## 2. Thermal loads and the feeder clock

All physical profiles use the topology's IANA `timezone` (default `UTC`). At step $i$ convert the absolute simulation start plus $i\Delta t$ seconds to local time. That instant selects the OpenDSS profile, outdoor temperature, PV irradiance, EV connection, DHW calendar and Day-Ahead price. Commands still carry absolute Unix timestamps. Local wall clock labels can repeat across a daylight-saving transition. The DHW generator uses a 365-day reference year, so February 29 uses February 28's schedule. Without a simulation epoch, standalone DHW previews start at midnight on `start_day`.

### Mixed tank and HVAC dynamics

Let $h=\Delta t/3600$ hours, $C$ denote thermal capacity in kWh/K, $R$ thermal resistance in K/kW, and $u$ the binary switch state. For volume $V_d$ drawn uniformly over the step from a tank of volume $V$, define $G_d=C V_d/(Vh)$. HVAC has $G_d=0$. The power $Q$ is $+u\,COP\,P_{rated}$ for heating and $-u\,COP\,P_{rated}$ for cooling. An uncoupled water heater additionally subtracts `water_draw_kw_th` (default 0.65 kW, set to zero for standby alone). Explicit DHW events replace that fixed draw.

$$C\frac{dT}{dt}=\frac{T_a-T}{R}+Q+G_d(T_m-T),\qquad
G=1/R+G_d,\quad T_\infty=(T_a/R+Q+G_d T_m)/G.$$

For a constant switch state over $s$ hours the exact update is

$$T(s)=T_\infty+(T(0)-T_\infty)\exp(-Gs/C).$$

The draw-only limit is $T_m+(T(0)-T_m)e^{-V_d/V}$. A 60 gal draw from a 50 gal tank initially at 50°C with 10°C mains leaves 22.05°C before heating. The tank is bounded below by mains temperature. A 50 gal tank defaults to $C=0.22$ kWh/K, scaled with `tank_volume_gal`. Insulated jacket resistance is **380 K/kW** with or without a schedule, giving 79 W at a 30 K differential.

The model integrates $G_d\int (T-T_m)\,dt$ for `delivered_thermal_kwh`. It records positive shortfalls from the requested hot-water energy at `tank_temp_f` separately in `unmet_thermal_kwh`. These thermal quantities are distinct from the electrical meter reading.

### Switching and verified relief

Heating latches on at the lower threshold and off at the upper one. Cooling reverses those thresholds. The solver splits an interval at each analytically computed crossing and at each compressor lockout expiry. `min_on_minutes` and `min_off_minutes` both default to zero. Electrical demand is nameplate kW times the fraction of the interval spent on. The default HVAC ambient temperature is $32+2.5\sin(\pi(\text{hour}-9)/12)$ °C.

A second thermostat advances without dispatch on the original draw trajectory. A device offers a full-step shed only if the shadow would consume for the entire interval and the controlled device can remain off. Signed `physical_kw` and `baseline_kw` are negative for consumption. The incremental response is

$$P_{relief}=P_{baseline,load}-P_{actual,load}=P_{physical}-P_{baseline}.$$

An already idle shadow supplies zero shed. Extra consumption in recovery gives negative relief. `actual_kw` is the command sent to the circuit, which depends on whether the base load already includes the equipment.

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

### 3.3 Plug-in vehicles (`ev`)

The default EV connects at 18:00 and leaves at 07:00 local time (`plug_in_hour`, `departure_hour`). Alternatively `connection_intervals` supplies pairs of inclusive plug-in and exclusive departure Unix timestamps. The default 7.2 kW L2 charger serves a 60 kWh battery at 40% initial SoC with limits of 10–95% and separate 92% charge and discharge efficiencies. The target is 80% SoC (`departure_soc`) unless `departure_energy_kwh` sets an absolute requirement. The model carries energy between sessions and assumes no driving withdrawals.

The grid-side SoC equation is the same as for stationary storage. Power is zero when disconnected and the interval-average limit scales with connected seconds. Uncontrolled charging starts immediately. Dispatch can delay charging only while the energy target remains reachable. The minimum energy to retain at interval end is the larger of the SoC floor and the target minus all remaining achievable charge. If the target is infeasible the charger runs at its feasible limit and reports `departure_shortfall_kwh`. Export requires an explicit boolean `v2g_enabled` set to true and energy above the retention floor.

## 4. Solar PV Smart Inverter (`pv`)

### 4.1 Simulated-Clock Irradiance Profile

Available DC-coupled AC active power $P_{avail}(t)$ is driven by the local feeder hour $h \in [0, 24)$ (`/tm` / `/operator/clock`) between sunrise $h_{rise}$ and sunset $h_{set}$:

$$P_{avail}(t) = \begin{cases} P_{rated}\,c_{cloud}\,\sin^{\alpha}\!\left(\pi\,\dfrac{h - h_{rise}}{h_{set} - h_{rise}}\right), & h_{rise} < h < h_{set} \\[8pt] 0, & \text{otherwise} \end{cases}$$

### 4.2 Apparent Power Circle Constraint (`Volt-Var` `CurveType=11`)

Per IEEE Std 1547-2018 Category B smart inverter capability, reactive power dispatch $Q(t)$ evaluated from the IEEE 2030.5 `DERCurve` (`CurveType=11`) at local OpenDSS bus voltage $V_{pu}(t)$ is constrained by inverter apparent power rating $S_{rated}$ ($\text{kVA}$):

$$|Q(t)| \le Q_{max}(t) = \sqrt{\max\!\left(0,\; S_{rated}^2 - P(t)^2\right)}$$

---

## 5. Deferrable appliances

The default washer, dishwasher and dryer profiles are piecewise constant over five-minute reference stages. For output bin $B_i$ of duration $\Delta t$, average power is $p_i=\sum_j p_j^{ref}|B_i\cap I_j|/\Delta t$. The final partial interval includes idle time. This preserves total kWh at one, five, fifteen and sixty minutes. An explicit `cycle_kw` list already contains per-step averages.

The reservation covers one stage, with signed energy $-1000p_i\Delta t/3600$ Wh rounded to the nearest whole Wh. Pausing a cycle holds its stage. In each house, washer and dishwasher fills follow that stage. A derived dryer waits for actual washer completion plus `dryer_delay_min` rounded up to a step boundary. The original household events remain available to the independent uncontrolled run.

## 6. Option B load reconciliation

Choose `load_name` by OpenDSS Load identifier. If omitted, a unique compatible service on the house bus can supply the mapping. An ambiguous service needs an explicit identifier. For each confirmed load $L$ compute the combined uncontrolled household consumption $S_L=\sum_{j\mapsto L}P_{j,uncontrolled}$ once per step.

$$P_{residual,L}=\max(0,P_{original,L}-S_L),\qquad
E_{mismatch,L}=\max(0,S_L-P_{original,L})\,\Delta t/3600.$$

The feeder receives the residual plus full physical consumption of confirmed devices. Original reactive demand remains in place. Each unclamped baseline step reconstructs the original demand. The live summary includes `disaggregation.clamp_warnings` and total `clamped_energy_kwh`. The explorer includes the total in `meta`. Unmatched households keep the original load intact and use incremental changes only. Neither path edits the source DSS or CSV files.

## 7. Default Residential Parameter Summary

| `der_type` / `appliance_role` | Key Parameters & Defaults | IEEE 2030.5 Primary Resources |
|---|---|---|
| `water_heater` | $P_{rated}=4.5\;\text{kW}$, $\text{COP}=0.98$, $R=380\;^\circ\text{C}/\text{kW}$, $C=0.22\;\text{kWh}/^\circ\text{C}$, $[T_{min},T_{max}]=[49,54]\;^\circ\text{C}$ (or `tank_temp_f`), $Q_{\text{draw}}(t)$ from `dhw-event-gen` | `/edev/{id}/lsl`, `/dr/1/actedc`, `/frq`, `/mup/{id}/mr` |
| `hvac` | $P_{rated}=3.5\;\text{kW}$, $\text{COP}=3.2$, $R=2.2\;^\circ\text{C}/\text{kW}$, $C=1.8\;\text{kWh}/^\circ\text{C}$, $[T_{min},T_{max}]=[21.5,23.5]\;^\circ\text{C}$, $T_{amb,0}=32\;^\circ\text{C}$ | `/edev/{id}/lsl`, `/dr/1/actedc`, `/frq`, `/mup/{id}/mr` |
| `battery` | $P_{rated}=5.0\;\text{kW}$, $E_{cap}=13.5\;\text{kWh}$, $\text{SoC}_{0}=0.55$, $[\text{SoC}_{min},\text{SoC}_{max}]=[0.15,0.90]$, $\eta_c=\eta_d=0.95$ | `/frq`, `/frp`, `/derp/1/actderc`, `/mup/{id}/mr`, `/bill`, `/ppy` |
| `pv` | $P_{rated}=6.0\;\text{kW}$, $S_{rated}=6.6\;\text{kVA}$, $h_{rise}=6.0$, $h_{set}=18.5$, $\alpha=1.3$ | `/derp/1/dc` (`CurveType=11`), `/frq`, `/derp/1/actderc`, `/mup/{id}/mr` |
| `appliance` (`cw`, `dw`, `dryer`) | `cw`: $0.8\;\text{kW}$ peak (~30m); `dw`: $1.2\;\text{kW}$ peak (~55m); `dryer`: $4.5\;\text{kW}$ peak (`dryer_duration_min=45m`) | `/frq`, `/frp`, `/dr/1/actedc`, `/mup/{id}/mr` |

Use the per-DER `model_params` object for device-specific overrides.

---

## 8. References

1. D. P. Chassin, K. Schneider, and C. Gerkensmeyer, "GridLAB-D: An open-source power systems modeling and simulation environment," in *Proc. IEEE/PES Transmission and Distribution Conf. Expo.*, Chicago, IL, USA, Apr. 2008, pp. 1–5.
2. N. Lu, "An evaluation of the HVAC load potential for providing load balancing service," *IEEE Trans. Smart Grid*, vol. 3, no. 3, pp. 1263–1270, Sep. 2012.
3. J. L. Mathieu, S. Koch, and D. S. Callaway, "State estimation and control of electric loads to manage real-time energy imbalance," *IEEE Trans. Power Syst.*, vol. 28, no. 1, pp. 430–440, Feb. 2013.
4. R. Hendron, J. Burch, and G. Barker, *Tool for Generating Realistic Residential Hot Water Event Schedules*, National Renewable Energy Laboratory (NREL), Golden, CO, USA, Tech. Rep. NREL/CP-550-47685 (Building America DHW Event Schedule Generator; Python port: `Tylores/dhw-event-gen`), 2010.
5. *IEEE Standard for Interconnection and Interoperability of Distributed Energy Resources with Associated Electric Power Systems Interfaces*, IEEE Std 1547-2018, Apr. 2018.
6. *IEEE Standard for Smart Energy Profile Application Protocol*, IEEE Std 2030.5-2018, Oct. 2018.
7. Common Smart Inverter Profile (CSIP), *IEEE 2030.5 Implementation Guide for Smart Inverters*, SunSpec Alliance, v2.1, 2018.

