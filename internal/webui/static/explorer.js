/* Grid Service Algorithm Explorer (/ui/explorer) — Interactive Schema & Canvas Controller */
(function () {
  "use strict";

  const state = {
    schemas: [],
    savedConfigs: [],
    activeAlgoId: "",
    paramsByAlgo: {},
    result: null,
    stepIdx: 0,
    playTimer: null,
    isRunning: false,
  };

  function el(id) {
    return document.getElementById(id);
  }

  function escapeHtml(s) {
    return String(s == null ? "" : s)
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function activeSchema() {
    return state.schemas.find((s) => s.id === state.activeAlgoId) || state.schemas[0] || null;
  }

  function ensureDefaultParams(schema) {
    if (!schema) return {};
    if (!state.paramsByAlgo[schema.id]) {
      const defaults = {};
      (schema.params || []).forEach((p) => {
        defaults[p.key] = p.default;
      });
      state.paramsByAlgo[schema.id] = defaults;
    }
    return state.paramsByAlgo[schema.id];
  }

  function stopPlayback() {
    if (state.playTimer !== null) {
      clearInterval(state.playTimer);
      state.playTimer = null;
    }
    const btn = el("btn-scrub-play");
    if (btn) btn.textContent = "Play";
  }

  // ── Schema Loading & Auto-Rendered UI ──

  async function loadSchemas(refresh) {
    const url = refresh ? "/ui/api/explorer/schema?refresh=1" : "/ui/api/explorer/schema";
    const resp = await fetch(url);
    if (!resp.ok) {
      throw new Error("Failed to load Python algorithm schema (" + resp.status + ")");
    }
    const payload = await resp.json();
    state.schemas = payload.algorithms || [];
    state.savedConfigs = payload.configs || [];

    if (!state.activeAlgoId && state.schemas.length > 0) {
      const deconf = state.schemas.find((a) => a.id === "deconfliction");
      state.activeAlgoId = deconf ? deconf.id : state.schemas[0].id;
    }

    renderAlgoTabs();
    selectAlgorithm(state.activeAlgoId, true);
  }

  function renderAlgoTabs() {
    const bar = el("exp-algo-tabs");
    if (!bar) return;
    bar.innerHTML = "";
    state.schemas.forEach((algo) => {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.role = "tab";
      btn.className = "exp-tab-btn" + (algo.id === state.activeAlgoId ? " active" : "");
      btn.dataset.algoId = algo.id;
      btn.innerHTML =
        '<span class="exp-tab-name">' +
        escapeHtml(algo.name) +
        "</span>" +
        (algo.id === "deconfliction" ? '<span class="badge badge-accent" style="font-size:10px;">Game</span>' : "");
      btn.addEventListener("click", () => selectAlgorithm(algo.id, true));
      bar.appendChild(btn);
    });
  }

  function renderSavedConfigsDropdown() {
    const sel = el("exp-saved-config");
    if (!sel) return;
    const matching = state.savedConfigs.filter((c) => c.algorithm_id === state.activeAlgoId);
    sel.innerHTML = '<option value="">Saved Configurations (' + matching.length + ")…</option>";
    matching.forEach((cfg) => {
      const opt = document.createElement("option");
      opt.value = cfg.id;
      opt.textContent = cfg.name;
      sel.appendChild(opt);
    });
  }

  function renderParamsPanel() {
    const schema = activeSchema();
    const container = el("exp-params-container");
    const jsonPre = el("exp-schema-json");
    if (!schema || !container) return;

    const params = ensureDefaultParams(schema);
    el("exp-params-title").textContent = schema.name + " Parameters";
    el("exp-objective-text").textContent = schema.objective_label || schema.subtitle || "";
    if (jsonPre) {
      jsonPre.textContent = JSON.stringify(schema, null, 2);
    }

    // Group parameters dynamically by PARAM_SCHEMA `group`
    const groups = [];
    const byGroup = {};
    (schema.params || []).forEach((p) => {
      const g = p.group || "Parameters";
      if (!byGroup[g]) {
        byGroup[g] = [];
        groups.push(g);
      }
      byGroup[g].push(p);
    });

    container.innerHTML = "";
    groups.forEach((gName) => {
      const sec = document.createElement("div");
      sec.className = "exp-param-group";
      const hdr = document.createElement("div");
      hdr.className = "exp-param-group-title";
      hdr.textContent = gName;
      sec.appendChild(hdr);

      byGroup[gName].forEach((p) => {
        const curVal = params[p.key] !== undefined ? params[p.key] : p.default;
        const row = document.createElement("div");
        row.className = "exp-param-row";

        const top = document.createElement("div");
        top.className = "exp-param-header";
        top.innerHTML =
          '<label class="exp-param-label" for="param-num-' +
          escapeHtml(p.key) +
          '">' +
          escapeHtml(p.label) +
          "</label>" +
          '<span class="exp-param-unit mono">' +
          escapeHtml(p.unit || "") +
          "</span>";

        const ctrl = document.createElement("div");
        ctrl.className = "exp-param-inputs";

        const slider = document.createElement("input");
        slider.type = "range";
        slider.min = String(p.min);
        slider.max = String(p.max);
        slider.step = String(p.step);
        slider.value = String(curVal);
        slider.className = "exp-slider";

        const num = document.createElement("input");
        num.type = "number";
        num.id = "param-num-" + p.key;
        num.min = String(p.min);
        num.max = String(p.max);
        num.step = String(p.step);
        num.value = String(curVal);
        num.className = "inline-input exp-num-input mono";

        const syncVal = (raw) => {
          let v = parseFloat(raw);
          if (isNaN(v)) return;
          v = Math.max(p.min, Math.min(p.max, v));
          if (p.type === "int") v = Math.round(v);
          params[p.key] = v;
          slider.value = String(v);
          num.value = String(v);
        };
        slider.addEventListener("input", () => syncVal(slider.value));
        num.addEventListener("change", () => syncVal(num.value));

        ctrl.appendChild(slider);
        ctrl.appendChild(num);
        row.appendChild(top);
        row.appendChild(ctrl);

        if (p.description) {
          const desc = document.createElement("div");
          desc.className = "exp-param-desc";
          desc.textContent = p.description;
          row.appendChild(desc);
        }
        sec.appendChild(row);
      });

      container.appendChild(sec);
    });
  }

  function selectAlgorithm(algoId, autoRun) {
    stopPlayback();
    state.activeAlgoId = algoId;
    document.querySelectorAll(".exp-tab-btn").forEach((btn) => {
      btn.classList.toggle("active", btn.dataset.algoId === algoId);
    });
    renderSavedConfigsDropdown();
    renderParamsPanel();
    if (autoRun) {
      runExplorer();
    }
  }

  // ── Headless OpenDSS Execution ──

  async function runExplorer() {
    const schema = activeSchema();
    if (!schema || state.isRunning) return;
    stopPlayback();
    state.isRunning = true;

    const btn = el("btn-exp-run");
    const badge = el("exp-solve-badge");
    if (btn) {
      btn.disabled = true;
      btn.textContent = "Solving OpenDSS…";
    }
    if (badge) {
      badge.className = "badge badge-warn mono";
      badge.textContent = "solving…";
    }

    try {
      const reqBody = {
        algorithm: schema.id,
        params: ensureDefaultParams(schema),
        feeder_dss: el("exp-feeder-dss") ? el("exp-feeder-dss").value : "",
        fleet_config: el("exp-fleet-config") ? el("exp-fleet-config").value : "auto",
        steps: parseInt(el("exp-steps") ? el("exp-steps").value : "288", 10) || 288,
        step_seconds: 300,
      };
      const resp = await fetch("/ui/api/explorer/run", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(reqBody),
      });
      const data = await resp.json();
      if (!resp.ok) {
        throw new Error(data.error || "Explorer run failed (" + resp.status + ")");
      }
      state.result = data;
      const nSteps = (data.series && data.series.timestamps ? data.series.timestamps.length : 1);
      state.stepIdx = Math.min(state.stepIdx, Math.max(0, nSteps - 1));
      const rangeEl = el("exp-scrubber-range");
      if (rangeEl) {
        rangeEl.max = String(Math.max(0, nSteps - 1));
        rangeEl.value = String(state.stepIdx);
      }
      renderAllResults();
      if (badge) {
        badge.className = "badge badge-ok mono";
        badge.textContent = (data.meta ? data.meta.solve_sec.toFixed(2) : "0.00") + "s · " + (data.meta ? data.meta.backend : "");
      }
    } catch (err) {
      if (badge) {
        badge.className = "badge badge-danger mono";
        badge.textContent = "error";
      }
      el("exp-inspector-tbody").innerHTML =
        '<tr><td colspan="6" style="color:var(--danger);padding:14px;">' + escapeHtml(err.message) + "</td></tr>";
    } finally {
      state.isRunning = false;
      if (btn) {
        btn.disabled = false;
        btn.textContent = "Run OpenDSS";
      }
    }
  }

  // ── Render KPIs, Violation Strips, Objective Attainment, Charts, Inspector ──

  function renderAllResults() {
    const r = state.result;
    if (!r) return;
    renderKPIs(r);
    renderObjectivePanel(r);
    renderStepState();
  }

  function renderKPIs(r) {
    const m = r.meta || {};
    const s = r.series || {};
    el("kpi-feeder-main").textContent = m.feeder || "Feeder";
    el("kpi-feeder-sub").textContent =
      (m.homes || 0) + " homes (100% DHW) · " + (m.ders || 0) + " DERs · " + (m.solve_sec || 0).toFixed(2) + "s";

    const vViols = m.voltage_violation_steps || 0;
    const vWarns = m.voltage_warn_steps || 0;
    const minV = s.v_min_pu && s.v_min_pu.length ? Math.min.apply(null, s.v_min_pu) : 1.0;
    const maxV = s.v_max_pu && s.v_max_pu.length ? Math.max.apply(null, s.v_max_pu) : 1.0;
    el("kpi-volt-main").textContent = vViols + " viol · " + vWarns + " warn";
    el("kpi-volt-sub").textContent = "Range: " + minV.toFixed(4) + " – " + maxV.toFixed(4) + " pu";

    const tViols = m.thermal_violation_steps || 0;
    const cSteps = m.clamp_steps || 0;
    el("kpi-clamp-main").textContent = tViols + " ETP · " + cSteps + " clamp";
    el("kpi-clamp-sub").textContent = "Steps with thermal drift or BESS/Qmax clamp";

    const meanAtt = m.mean_attainment_pct != null ? m.mean_attainment_pct : 0;
    const worstAtt = m.worst_attainment_pct != null ? m.worst_attainment_pct : 0;
    el("kpi-obj-main").textContent = meanAtt.toFixed(1) + "%";
    el("kpi-obj-sub").textContent = "Worst step: " + worstAtt.toFixed(1) + "% (step " + (m.worst_step || 0) + ")";
  }

  function renderObjectivePanel(r) {
    const isDeconf = !!(r.deconfliction_breakdown && r.algorithm && r.algorithm.id === "deconfliction");
    el("exp-deconfliction-view").style.display = isDeconf ? "block" : "none";
    el("exp-single-view").style.display = isDeconf ? "none" : "block";

    if (isDeconf) {
      el("exp-attain-title").textContent = "Multi-Service Deconfliction Trade-Offs";
      el("exp-attain-subtitle").textContent =
        "Standalone uncontested ideal (100% dashed marker) vs. deconflicted service retention and loss.";
      const bd = r.deconfliction_breakdown;
      const bars = el("exp-deconf-bars");
      bars.innerHTML = "";
      (bd.services || []).forEach((svc) => {
        const pct = Math.max(0, Math.min(100, svc.achieved_pct || 0));
        const loss = Math.max(0, svc.loss_pct || 0);
        const tone = pct >= 85 ? "bar-ok" : pct >= 70 ? "bar-warn" : "bar-danger";
        const row = document.createElement("div");
        row.className = "exp-deconf-row";
        row.innerHTML =
          '<div class="exp-deconf-name">' +
          escapeHtml(svc.name) +
          "</div>" +
          '<div class="exp-deconf-track">' +
          '<div class="exp-deconf-fill ' +
          tone +
          '" style="width:' +
          pct.toFixed(1) +
          '%;"></div>' +
          '<div class="exp-deconf-ideal-mark" title="Standalone uncontested ideal (100%)"></div>' +
          "</div>" +
          '<div class="exp-deconf-nums mono">' +
          "<strong>" +
          pct.toFixed(1) +
          "%</strong>" +
          ' <span class="exp-loss-txt">(-' +
          loss.toFixed(1) +
          "%)</span>" +
          "</div>";
        bars.appendChild(row);
      });
      el("stat-deconf-mean").textContent = (bd.mean_retention_pct || 0).toFixed(1) + "%";
      el("stat-deconf-above85").textContent = (bd.services_above_85 || 0) + " / " + (bd.total_services || 4);
      el("stat-deconf-maxloss").textContent = "-" + (bd.max_single_service_loss_pct || 0).toFixed(1) + "%";
      el("stat-deconf-nash").textContent = (bd.nash_residual || 0).toFixed(4);
    } else {
      el("exp-attain-title").textContent = (r.algorithm ? r.algorithm.name : "Service") + " Objective Attainment (24h)";
      el("exp-attain-subtitle").textContent = "Desired (100%) vs. achieved attainment (%) with shaded shortfall gap.";
      const meanAtt = r.meta ? r.meta.mean_attainment_pct : 0;
      const worstAtt = r.meta ? r.meta.worst_attainment_pct : 0;
      el("stat-single-mean").textContent = meanAtt.toFixed(1) + "%";
      el("stat-single-worst").textContent = worstAtt.toFixed(1) + "%";
      el("stat-single-gap").textContent = "-" + Math.max(0, 100 - meanAtt).toFixed(1) + "%";
    }
  }

  function sevPill(elNode, label, sev) {
    if (!elNode) return;
    if (sev === 2) {
      elNode.className = "badge badge-danger";
      elNode.textContent = label + ": Violation";
    } else if (sev === 1) {
      elNode.className = "badge badge-warn";
      elNode.textContent = label + ": Warning";
    } else {
      elNode.className = "badge badge-ok";
      elNode.textContent = label + ": OK";
    }
  }

  function renderStepState() {
    const r = state.result;
    if (!r) return;
    const s = r.series || {};
    const v = r.violations || {};
    const n = (s.timestamps || []).length;
    if (n === 0) return;

    const t = Math.max(0, Math.min(n - 1, state.stepIdx));
    state.stepIdx = t;

    const rangeEl = el("exp-scrubber-range");
    if (rangeEl) rangeEl.value = String(t);

    el("exp-step-badge").textContent = (s.timestamps[t] || "00:00") + " · Step " + (t + 1) + " / " + n;
    sevPill(el("exp-pill-volt"), "Volt", (v.voltage || [])[t] || 0);
    sevPill(el("exp-pill-therm"), "Thermal", (v.thermal || [])[t] || 0);
    sevPill(el("exp-pill-clamp"), "Clamp", (v.clamp || [])[t] || 0);

    if (el("stat-single-step") && s.obj_pct && s.obj_pct[t] !== undefined) {
      el("stat-single-step").textContent = Number(s.obj_pct[t]).toFixed(1) + "%";
    }

    drawViolationStrip(el("strip-voltage"), v.voltage || [], t);
    drawViolationStrip(el("strip-thermal"), v.thermal || [], t);
    drawViolationStrip(el("strip-clamp"), v.clamp || [], t);

    if (!(r.deconfliction_breakdown && r.algorithm && r.algorithm.id === "deconfliction")) {
      drawAttainmentChart(el("chart-attainment"), s.timestamps || [], s.obj_pct || [], t);
    }
    drawPowerChart(el("chart-power"), s.timestamps || [], s.base_kw || [], s.algo_kw || [], s.target_kw || [], t);
    drawVoltageChart(el("chart-voltage"), s.timestamps || [], s.v_min_pu || [], s.v_med_pu || [], s.v_max_pu || [], t);
    renderInspectorTable(r, t);
  }

  function renderInspectorTable(r, t) {
    const tbody = el("exp-inspector-tbody");
    const ts = (r.series && r.series.timestamps && r.series.timestamps[t]) || "00:00";
    el("exp-inspector-title").textContent = "Step " + (t + 1) + " (" + ts + ") Bus & DER Dispatch Inspector";
    const rows = (r.der_snapshots && r.der_snapshots[t]) || [];
    if (!rows.length) {
      tbody.innerHTML = '<tr><td colspan="6" class="muted" style="text-align:center;padding:14px;">No DER snapshots available for this step.</td></tr>';
      return;
    }
    tbody.innerHTML = rows
      .map((row) => {
        const stCls =
          row.status === "violation"
            ? "badge-danger"
            : row.status === "clamped" || row.status === "warn"
            ? "badge-warn"
            : "badge-ok";
        const pSign = row.p_kw > 0 ? "+" : "";
        const qSign = row.q_kvar > 0 ? "+" : "";
        return (
          "<tr>" +
          '<td class="mono">' +
          escapeHtml(row.bus) +
          "</td>" +
          '<td><strong>' +
          escapeHtml(row.der) +
          '</strong> <span class="muted" style="font-size:11px;">' +
          escapeHtml(row.der_type || "") +
          "</span></td>" +
          '<td class="mono">[' +
          Number(row.flex_min_kw).toFixed(2) +
          ", " +
          Number(row.flex_max_kw).toFixed(2) +
          "]</td>" +
          '<td class="mono">' +
          pSign +
          Number(row.p_kw).toFixed(2) +
          " kW / " +
          qSign +
          Number(row.q_kvar).toFixed(2) +
          " kvar</td>" +
          '<td class="mono">' +
          Number(row.v_pu).toFixed(4) +
          " pu</td>" +
          '<td><span class="badge ' +
          stCls +
          '">' +
          escapeHtml(row.status) +
          "</span></td>" +
          "</tr>"
        );
      })
      .join("");
  }

  // ── Canvas Renderers (HiDPI, Click-to-Scrub) ──

  function prepCanvas(canvas) {
    if (!canvas) return null;
    const dpr = window.devicePixelRatio || 1;
    const rect = canvas.getBoundingClientRect();
    const w = Math.max(240, Math.floor(rect.width || 600));
    const h = Math.max(20, Math.floor(canvas.getAttribute("height") || 180));
    if (canvas.width !== w * dpr || canvas.height !== h * dpr) {
      canvas.width = w * dpr;
      canvas.height = h * dpr;
    }
    const ctx = canvas.getContext("2d");
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.clearRect(0, 0, w, h);
    return { ctx, w, h };
  }

  function drawViolationStrip(canvas, sevArr, activeStep) {
    const p = prepCanvas(canvas);
    if (!p || !sevArr.length) return;
    const { ctx, w, h } = p;
    const n = sevArr.length;
    const cellW = w / n;

    for (let i = 0; i < n; i++) {
      const s = sevArr[i];
      ctx.fillStyle = s === 2 ? "#dc2626" : s === 1 ? "#f59e0b" : "#bbf7d0";
      ctx.fillRect(i * cellW, 2, Math.max(1, cellW - (n > 140 ? 0.2 : 0.8)), h - 4);
    }
    // Active scrubber marker
    const cx = (activeStep + 0.5) * cellW;
    ctx.fillStyle = "#0f172a";
    ctx.fillRect(cx - 1.25, 0, 2.5, h);
  }

  function drawGridAxes(ctx, pad, w, h, yMin, yMax, ticks, labels, fmtY) {
    const pw = w - pad.l - pad.r;
    const ph = h - pad.t - pad.b;
    ctx.strokeStyle = "#e2e8f0";
    ctx.lineWidth = 1;
    ctx.font = "11px monospace";
    ctx.fillStyle = "#64748b";

    for (let i = 0; i <= ticks; i++) {
      const frac = i / ticks;
      const y = pad.t + ph * (1 - frac);
      const val = yMin + (yMax - yMin) * frac;
      ctx.beginPath();
      ctx.moveTo(pad.l, y);
      ctx.lineTo(pad.l + pw, y);
      ctx.stroke();
      ctx.textAlign = "right";
      ctx.fillText(fmtY(val), pad.l - 6, y + 3.5);
    }

    const n = labels.length;
    if (n > 1) {
      ctx.textAlign = "center";
      const xTicks = 5;
      for (let i = 0; i <= xTicks; i++) {
        const idx = Math.round(((n - 1) * i) / xTicks);
        const x = pad.l + (pw * idx) / (n - 1);
        ctx.fillText(labels[idx] || "", x, h - 6);
      }
    }
  }

  function drawScrubberCursor(ctx, pad, w, h, n, activeStep) {
    if (n <= 1) return;
    const pw = w - pad.l - pad.r;
    const x = pad.l + (pw * activeStep) / (n - 1);
    ctx.save();
    ctx.strokeStyle = "#0f172a";
    ctx.lineWidth = 1.5;
    ctx.setLineDash([4, 3]);
    ctx.beginPath();
    ctx.moveTo(x, pad.t);
    ctx.lineTo(x, h - pad.b);
    ctx.stroke();
    ctx.restore();
  }

  function drawAttainmentChart(canvas, labels, objPct, activeStep) {
    const p = prepCanvas(canvas);
    if (!p || !objPct.length) return;
    const { ctx, w, h } = p;
    const pad = { l: 44, r: 16, t: 14, b: 22 };
    const pw = w - pad.l - pad.r;
    const ph = h - pad.t - pad.b;
    const n = objPct.length;
    const xAt = (i) => pad.l + (n > 1 ? (pw * i) / (n - 1) : 0);
    const yAt = (val) => pad.t + ph * (1 - Math.max(0, Math.min(100, val)) / 100);

    drawGridAxes(ctx, pad, w, h, 0, 100, 4, labels, (v) => Math.round(v) + "%");

    // Shaded shortfall gap between 100% ideal and achieved curve
    ctx.save();
    ctx.fillStyle = "rgba(239, 68, 68, 0.12)";
    ctx.beginPath();
    ctx.moveTo(xAt(0), yAt(100));
    for (let i = 0; i < n; i++) ctx.lineTo(xAt(i), yAt(objPct[i]));
    ctx.lineTo(xAt(n - 1), yAt(100));
    ctx.closePath();
    ctx.fill();
    ctx.restore();

    // 100% desired ideal dashed line
    ctx.save();
    ctx.strokeStyle = "#16a34a";
    ctx.lineWidth = 1.5;
    ctx.setLineDash([5, 4]);
    ctx.beginPath();
    ctx.moveTo(pad.l, yAt(100));
    ctx.lineTo(pad.l + pw, yAt(100));
    ctx.stroke();
    ctx.restore();

    // Achieved curve
    ctx.strokeStyle = "#0284c7";
    ctx.lineWidth = 2.2;
    ctx.beginPath();
    for (let i = 0; i < n; i++) {
      const x = xAt(i);
      const y = yAt(objPct[i]);
      if (i === 0) ctx.moveTo(x, y);
      else ctx.lineTo(x, y);
    }
    ctx.stroke();

    drawScrubberCursor(ctx, pad, w, h, n, activeStep);
  }

  function drawPowerChart(canvas, labels, baseKw, algoKw, targetKw, activeStep) {
    const p = prepCanvas(canvas);
    if (!p || !algoKw.length) return;
    const { ctx, w, h } = p;
    const pad = { l: 52, r: 16, t: 24, b: 22 };
    const pw = w - pad.l - pad.r;
    const ph = h - pad.t - pad.b;
    const n = algoKw.length;

    const allVals = baseKw.concat(algoKw, targetKw);
    let yMin = Math.min.apply(null, allVals);
    let yMax = Math.max.apply(null, allVals);
    const span = Math.max(1, yMax - yMin);
    yMin = Math.max(0, yMin - 0.1 * span);
    yMax = yMax + 0.12 * span;

    const xAt = (i) => pad.l + (n > 1 ? (pw * i) / (n - 1) : 0);
    const yAt = (v) => pad.t + ph * (1 - (v - yMin) / Math.max(1e-6, yMax - yMin));

    drawGridAxes(ctx, pad, w, h, yMin, yMax, 4, labels, (v) => v.toFixed(0));

    const drawLine = (arr, color, width, dash) => {
      ctx.save();
      ctx.strokeStyle = color;
      ctx.lineWidth = width;
      if (dash) ctx.setLineDash(dash);
      ctx.beginPath();
      for (let i = 0; i < arr.length; i++) {
        const x = xAt(i);
        const y = yAt(arr[i]);
        if (i === 0) ctx.moveTo(x, y);
        else ctx.lineTo(x, y);
      }
      ctx.stroke();
      ctx.restore();
    };

    drawLine(baseKw, "#94a3b8", 1.6, [5, 4]);
    drawLine(targetKw, "#d97706", 1.5, [2, 3]);
    drawLine(algoKw, "#0284c7", 2.3, null);

    // Legend
    ctx.font = "11px sans-serif";
    ctx.textAlign = "left";
    const leg = [
      ["Baseline", "#94a3b8"],
      ["Target", "#d97706"],
      ["Algorithm", "#0284c7"],
    ];
    let lx = pad.l;
    leg.forEach(([txt, col]) => {
      ctx.fillStyle = col;
      ctx.fillRect(lx, 7, 10, 3);
      ctx.fillStyle = "#334155";
      ctx.fillText(txt, lx + 14, 12);
      lx += 74;
    });

    drawScrubberCursor(ctx, pad, w, h, n, activeStep);
  }

  function drawVoltageChart(canvas, labels, vMinArr, vMedArr, vMaxArr, activeStep) {
    const p = prepCanvas(canvas);
    if (!p || !vMedArr.length) return;
    const { ctx, w, h } = p;
    const pad = { l: 52, r: 16, t: 24, b: 22 };
    const pw = w - pad.l - pad.r;
    const ph = h - pad.t - pad.b;
    const n = vMedArr.length;

    const yMin = Math.min(0.93, Math.min.apply(null, vMinArr) - 0.008);
    const yMax = Math.max(1.07, Math.max.apply(null, vMaxArr) + 0.008);
    const xAt = (i) => pad.l + (n > 1 ? (pw * i) / (n - 1) : 0);
    const yAt = (v) => pad.t + ph * (1 - (v - yMin) / Math.max(1e-6, yMax - yMin));

    drawGridAxes(ctx, pad, w, h, yMin, yMax, 4, labels, (v) => v.toFixed(3));

    // Min-Max shaded envelope
    ctx.save();
    ctx.fillStyle = "rgba(14, 165, 233, 0.16)";
    ctx.beginPath();
    for (let i = 0; i < n; i++) {
      const x = xAt(i);
      const y = yAt(vMaxArr[i]);
      if (i === 0) ctx.moveTo(x, y);
      else ctx.lineTo(x, y);
    }
    for (let i = n - 1; i >= 0; i--) {
      ctx.lineTo(xAt(i), yAt(vMinArr[i]));
    }
    ctx.closePath();
    ctx.fill();
    ctx.restore();

    // ANSI ±5% dashed lines (0.95 & 1.05 pu)
    ctx.save();
    ctx.strokeStyle = "#dc2626";
    ctx.lineWidth = 1.2;
    ctx.setLineDash([5, 4]);
    [0.95, 1.05].forEach((bound) => {
      const y = yAt(bound);
      ctx.beginPath();
      ctx.moveTo(pad.l, y);
      ctx.lineTo(pad.l + pw, y);
      ctx.stroke();
    });
    ctx.restore();

    // Median curve
    ctx.strokeStyle = "#0369a1";
    ctx.lineWidth = 2.2;
    ctx.beginPath();
    for (let i = 0; i < n; i++) {
      const x = xAt(i);
      const y = yAt(vMedArr[i]);
      if (i === 0) ctx.moveTo(x, y);
      else ctx.lineTo(x, y);
    }
    ctx.stroke();

    // Legend
    ctx.font = "11px sans-serif";
    ctx.textAlign = "left";
    ctx.fillStyle = "rgba(14,165,233,0.45)";
    ctx.fillRect(pad.l, 5, 10, 8);
    ctx.fillStyle = "#334155";
    ctx.fillText("Min–Max", pad.l + 14, 12);
    ctx.fillStyle = "#0369a1";
    ctx.fillRect(pad.l + 78, 8, 10, 3);
    ctx.fillStyle = "#334155";
    ctx.fillText("Median", pad.l + 92, 12);
    ctx.fillStyle = "#dc2626";
    ctx.fillRect(pad.l + 148, 8, 10, 2);
    ctx.fillStyle = "#334155";
    ctx.fillText("ANSI ±5%", pad.l + 162, 12);

    drawScrubberCursor(ctx, pad, w, h, n, activeStep);
  }

  function bindClickToScrub(canvas, padLeft, padRight) {
    if (!canvas) return;
    canvas.addEventListener("click", (ev) => {
      if (!state.result || !state.result.series || !state.result.series.timestamps) return;
      const n = state.result.series.timestamps.length;
      if (n <= 1) return;
      const rect = canvas.getBoundingClientRect();
      const x = ev.clientX - rect.left;
      const pw = Math.max(1, rect.width - padLeft - padRight);
      const frac = Math.max(0, Math.min(1, (x - padLeft) / pw));
      state.stepIdx = Math.round(frac * (n - 1));
      renderStepState();
    });
  }

  // ── Save Configuration Modal ──

  function openSaveModal() {
    const schema = activeSchema();
    if (!schema) return;
    el("exp-modal-algo-name").textContent = schema.name;
    el("exp-modal-cfg-name").value = "";
    el("exp-modal-error").style.display = "none";
    el("exp-save-modal").style.display = "flex";
    el("exp-modal-cfg-name").focus();
  }

  function closeSaveModal() {
    el("exp-save-modal").style.display = "none";
  }

  async function saveCurrentConfig() {
    const schema = activeSchema();
    if (!schema) return;
    const name = (el("exp-modal-cfg-name").value || "").trim();
    const errBox = el("exp-modal-error");
    if (!name) {
      errBox.textContent = "Please enter a name for this configuration.";
      errBox.style.display = "block";
      return;
    }

    const resp = await fetch("/ui/api/explorer/configs/save", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        algorithm_id: schema.id,
        name: name,
        params: ensureDefaultParams(schema),
      }),
    });
    const data = await resp.json();
    if (!resp.ok) {
      errBox.textContent = data.error || "Failed to save configuration.";
      errBox.style.display = "block";
      return;
    }

    // Refresh local list and select the newly saved config
    const idx = state.savedConfigs.findIndex((c) => c.id === data.id);
    if (idx >= 0) state.savedConfigs[idx] = data;
    else state.savedConfigs.unshift(data);
    renderSavedConfigsDropdown();
    el("exp-saved-config").value = data.id;
    closeSaveModal();
  }

  // ── Initialization & Event Bindings ──

  function init() {
    el("btn-exp-run").addEventListener("click", runExplorer);

    el("btn-exp-reset-params").addEventListener("click", () => {
      const schema = activeSchema();
      if (!schema) return;
      delete state.paramsByAlgo[schema.id];
      ensureDefaultParams(schema);
      renderParamsPanel();
    });

    el("exp-saved-config").addEventListener("change", (ev) => {
      const id = ev.target.value;
      const cfg = state.savedConfigs.find((c) => c.id === id);
      if (!cfg) return;
      state.paramsByAlgo[cfg.algorithm_id] = Object.assign({}, cfg.params || {});
      renderParamsPanel();
      runExplorer();
    });

    el("btn-exp-save-open").addEventListener("click", openSaveModal);
    el("btn-exp-save-close").addEventListener("click", closeSaveModal);
    el("btn-exp-save-cancel").addEventListener("click", closeSaveModal);
    el("btn-exp-save-confirm").addEventListener("click", saveCurrentConfig);

    el("exp-scrubber-range").addEventListener("input", (ev) => {
      stopPlayback();
      state.stepIdx = parseInt(ev.target.value, 10) || 0;
      renderStepState();
    });

    el("btn-scrub-prev").addEventListener("click", () => {
      stopPlayback();
      state.stepIdx = Math.max(0, state.stepIdx - 1);
      renderStepState();
    });

    el("btn-scrub-next").addEventListener("click", () => {
      stopPlayback();
      const n = state.result && state.result.series ? state.result.series.timestamps.length : 1;
      state.stepIdx = Math.min(Math.max(0, n - 1), state.stepIdx + 1);
      renderStepState();
    });

    el("btn-scrub-play").addEventListener("click", () => {
      if (state.playTimer !== null) {
        stopPlayback();
        return;
      }
      const n = state.result && state.result.series ? state.result.series.timestamps.length : 0;
      if (n <= 1) return;
      el("btn-scrub-play").textContent = "Pause";
      state.playTimer = setInterval(() => {
        state.stepIdx = (state.stepIdx + 1) % n;
        renderStepState();
      }, 140);
    });

    bindClickToScrub(el("strip-voltage"), 0, 0);
    bindClickToScrub(el("strip-thermal"), 0, 0);
    bindClickToScrub(el("strip-clamp"), 0, 0);
    bindClickToScrub(el("chart-attainment"), 44, 16);
    bindClickToScrub(el("chart-power"), 52, 16);
    bindClickToScrub(el("chart-voltage"), 52, 16);

    window.addEventListener("resize", () => {
      if (state.result) renderStepState();
    });

    loadSchemas(false).catch((err) => {
      const bar = el("exp-algo-tabs");
      if (bar) bar.innerHTML = '<span style="color:var(--danger);">' + escapeHtml(err.message) + "</span>";
    });
  }

  document.addEventListener("DOMContentLoaded", init);
})();
