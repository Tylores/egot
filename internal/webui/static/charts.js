// Lightweight zero-dependency HTML5 <canvas> time-series line/bar chart renderer
// for Run Details (/ui/runs/{runID}) and Baseline vs. Service Comparison (/ui/compare).
(function () {
  "use strict";

  // One observer per chart container. Replace its data on subsequent draws.
  const charts = new Map();
  const observer = new ResizeObserver(entries => {
    for (const {target} of entries) charts.get(target)?.();
  });
  function observe(draw) {
    return (id, data) => {
      const canvas = document.getElementById(id);
      if (!canvas) return;
      const parent = canvas.parentElement;
      charts.set(parent, () => draw(id, data));
      observer.observe(parent);
      draw(id, data);
    };
  }
  function watchDPR() {
    matchMedia("(resolution: " + window.devicePixelRatio + "dppx)").addEventListener("change", () => {
      charts.forEach(redraw => redraw());
      watchDPR();
    }, {once: true});
  }
  watchDPR();

  function drawLineChart(canvasId, cfg) {
    var canvas = document.getElementById(canvasId);
    if (!canvas) return;
    var parent = canvas.parentElement;
    var rect = parent.getBoundingClientRect();
    var dpr = window.devicePixelRatio || 1;
    var w = Math.max(260, rect.width || 480);
    var h = Math.max(180, rect.height || 230);
    canvas.width = Math.floor(w * dpr);
    canvas.height = Math.floor(h * dpr);
    var ctx = canvas.getContext("2d");
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.clearRect(0, 0, w, h);

    var labels = cfg.labels || [];
    var series = cfg.series || [];
    var refLines = (cfg.refLines || []).filter(line => Number.isFinite(line.value));

    var allVals = [];
    series.forEach(function (s) {
      (s.values || []).forEach(function (v) {
        if (Number.isFinite(v)) allVals.push(v);
      });
    });
    const observed = allVals.length > 0;
    refLines.forEach(function (rl) {
      allVals.push(rl.value);
    });

    if (!labels.length || !observed) {
      ctx.fillStyle = "#64748b";
      ctx.font = "12px -apple-system, BlinkMacSystemFont, sans-serif";
      ctx.fillText("No step telemetry available.", 18, h / 2);
      return;
    }

    var minV = Math.min.apply(null, allVals);
    var maxV = Math.max.apply(null, allVals);
    if (Math.abs(maxV - minV) < 1e-6) {
      minV -= 0.5;
      maxV += 0.5;
    } else {
      var padV = (maxV - minV) * 0.1;
      minV -= padV;
      maxV += padV;
    }

    var padL = 56, padR = 16, padT = 26, padB = 28;
    var plotW = Math.max(40, w - padL - padR);
    var plotH = Math.max(40, h - padT - padB);

    function xFor(i) {
      if (labels.length <= 1) return padL + plotW / 2;
      return padL + (i / (labels.length - 1)) * plotW;
    }
    function yFor(v) {
      return padT + plotH - ((v - minV) / (maxV - minV)) * plotH;
    }

    // Horizontal gridlines & Y ticks
    ctx.strokeStyle = "#e2e8f0";
    ctx.lineWidth = 1;
    ctx.fillStyle = "#64748b";
    ctx.font = "11px ui-monospace, SFMono-Regular, Menlo, monospace";
    var ticks = 4;
    for (var t = 0; t <= ticks; t++) {
      var val = minV + ((maxV - minV) * t) / ticks;
      var y = yFor(val);
      ctx.beginPath();
      ctx.moveTo(padL, y);
      ctx.lineTo(padL + plotW, y);
      ctx.stroke();
      var fmt = cfg.decimals !== undefined ? val.toFixed(cfg.decimals) : val.toFixed(3);
      ctx.fillText(fmt, 6, y + 3.5);
    }

    // Reference lines (e.g. ANSI 0.95 / 1.05 pu limits)
    refLines.forEach(function (rl) {
      var ry = yFor(rl.value);
      ctx.save();
      ctx.strokeStyle = rl.color || "#d97706";
      ctx.setLineDash([4, 4]);
      ctx.lineWidth = 1.2;
      ctx.beginPath();
      ctx.moveTo(padL, ry);
      ctx.lineTo(padL + plotW, ry);
      ctx.stroke();
      if (rl.label) {
        ctx.fillStyle = rl.color || "#d97706";
        ctx.font = "600 10px -apple-system, sans-serif";
        ctx.fillText(rl.label, padL + plotW - 72, ry - 4);
      }
      ctx.restore();
    });

    // X axis labels
    ctx.fillStyle = "#64748b";
    ctx.font = "11px ui-monospace, SFMono-Regular, Menlo, monospace";
    var stepStride = Math.max(1, Math.ceil(labels.length / 8));
    for (var xi = 0; xi < labels.length; xi += stepStride) {
      ctx.fillText(String(labels[xi]), xFor(xi) - 6, padT + plotH + 17);
    }

    // Series curves
    series.forEach(function (s) {
      var vals = s.values || [];
      if (!vals.length) return;
      ctx.save();
      ctx.strokeStyle = s.color || "#0284c7";
      ctx.lineWidth = s.width || 2;
      if (s.dashed) ctx.setLineDash([5, 4]);
      ctx.beginPath();
      for (var i = 0; i < vals.length; i++) {
        if (!Number.isFinite(vals[i])) continue;
        var px = xFor(i);
        var py = yFor(vals[i]);
        if (!Number.isFinite(vals[i - 1])) ctx.moveTo(px, py);
        else ctx.lineTo(px, py);
      }
      ctx.stroke();

      if (vals.length <= 36) {
        ctx.setLineDash([]);
        ctx.fillStyle = s.color || "#0284c7";
        for (var j = 0; j < vals.length; j++) {
          ctx.beginPath();
          if (!Number.isFinite(vals[j])) continue;
          ctx.arc(xFor(j), yFor(vals[j]), 2.6, 0, Math.PI * 2);
          ctx.fill();
        }
      }
      ctx.restore();
    });

    // Legend top strip
    var lx = padL;
    ctx.font = "600 11.5px -apple-system, BlinkMacSystemFont, sans-serif";
    series.forEach(function (s) {
      ctx.fillStyle = s.color || "#0284c7";
      ctx.fillRect(lx, 8, 12, 3);
      ctx.fillStyle = "#1e293b";
      ctx.fillText(s.name, lx + 16, 13);
      lx += ctx.measureText(s.name).width + 32;
    });
  }

  function formatStepClock(stepIdx, stepSeconds) {
    var totalMin = Math.floor((stepIdx * (stepSeconds || 300)) / 60);
    var hh = Math.floor(totalMin / 60) % 24;
    var mm = totalMin % 60;
    return (hh < 10 ? "0" + hh : String(hh)) + ":" + (mm < 10 ? "0" + mm : String(mm));
  }

  // Original vs. Disaggregated Base Load 24h highlighted chart for /ui/ders.
  function drawHouseDisaggChart(canvasId, preview) {
    var canvas = document.getElementById(canvasId);
    if (!canvas || !preview) return;
    var parent = canvas.parentElement;
    var rect = parent ? parent.getBoundingClientRect() : { width: 640, height: 260 };
    var dpr = window.devicePixelRatio || 1;
    var w = Math.max(300, rect.width || 640);
    var h = Math.max(220, rect.height || 260);
    canvas.width = Math.floor(w * dpr);
    canvas.height = Math.floor(h * dpr);
    var ctx = canvas.getContext("2d");
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.clearRect(0, 0, w, h);

    var orig = preview.orig_kw || [];
    var disagg = preview.disagg_base_kw || [];
    var uncoord = preview.der_uncoord_kw || [];
    var clamped = preview.clamped_steps || [];
    var n = Math.min(orig.length, disagg.length);
    if (!n) {
      ctx.fillStyle = "#64748b";
      ctx.font = "12px -apple-system, BlinkMacSystemFont, sans-serif";
      ctx.fillText("Click 'Preview Profile' to render 24-hour Original vs. Modified house load.", 18, h / 2);
      return;
    }

    var maxV = 1.0;
    for (var i = 0; i < n; i++) {
      if (Number.isFinite(orig[i]) && orig[i] > maxV) maxV = orig[i];
      if (Number.isFinite(disagg[i]) && disagg[i] > maxV) maxV = disagg[i];
      if (Number.isFinite(uncoord[i]) && uncoord[i] > maxV) maxV = uncoord[i];
    }
    maxV = maxV * 1.12;
    var minV = 0.0;

    var padL = 54, padR = 18, padT = 32, padB = 28;
    var plotW = Math.max(60, w - padL - padR);
    var plotH = Math.max(60, h - padT - padB);

    function xFor(idx) {
      if (n <= 1) return padL + plotW / 2;
      return padL + (idx / (n - 1)) * plotW;
    }
    function yFor(v) {
      var clampedV = Math.max(minV, Math.min(maxV, v));
      return padT + plotH - ((clampedV - minV) / (maxV - minV)) * plotH;
    }

    // Gridlines & kW Y-axis ticks
    ctx.strokeStyle = "#e2e8f0";
    ctx.lineWidth = 1;
    ctx.fillStyle = "#64748b";
    ctx.font = "11px ui-monospace, SFMono-Regular, Menlo, monospace";
    var ticks = 4;
    for (var t = 0; t <= ticks; t++) {
      var val = minV + ((maxV - minV) * t) / ticks;
      var y = yFor(val);
      ctx.beginPath();
      ctx.moveTo(padL, y);
      ctx.lineTo(padL + plotW, y);
      ctx.stroke();
      ctx.fillText(val.toFixed(2) + " kW", 4, y + 3.5);
    }

    // X-axis 3-hour time ticks
    var stepSec = preview.step_seconds || 300;
    var stride = Math.max(1, Math.round(10800 / stepSec));
    for (var xi = 0; xi < n; xi += stride) {
      ctx.fillText(formatStepClock(xi, stepSec), xFor(xi) - 14, padT + plotH + 18);
    }

    // Shaded highlight band between Original Load (top) and Disaggregated Base Load (bottom)
    ctx.save();
    ctx.fillStyle = "rgba(245, 158, 11, 0.28)";
    for (let i = 1; i < n; i++) {
      if (![orig[i-1], orig[i], disagg[i-1], disagg[i]].every(Number.isFinite)) continue;
      ctx.beginPath();
      ctx.moveTo(xFor(i-1), yFor(orig[i-1]));
      ctx.lineTo(xFor(i), yFor(orig[i]));
      ctx.lineTo(xFor(i), yFor(disagg[i]));
      ctx.lineTo(xFor(i-1), yFor(disagg[i-1]));
      ctx.closePath();
      ctx.fill();
    }
    ctx.restore();

    // Optional thin dotted trace for raw uncoordinated DHW + Appliance kW (shows spikes exceeding P_orig)
    if (uncoord.length >= n) {
      ctx.save();
      ctx.strokeStyle = "rgba(217, 119, 6, 0.65)";
      ctx.lineWidth = 1.2;
      ctx.setLineDash([2, 3]);
      ctx.beginPath();
      for (var u = 0; u < n; u++) {
        if (!Number.isFinite(uncoord[u])) continue;
      var ux = xFor(u);
        var uy = yFor(uncoord[u]);
        if (!Number.isFinite(uncoord[u - 1])) ctx.moveTo(ux, uy);
        else ctx.lineTo(ux, uy);
      }
      ctx.stroke();
      ctx.restore();
    }

    // Original House Load (dashed reference line)
    ctx.save();
    ctx.strokeStyle = "#334155";
    ctx.lineWidth = 1.9;
    ctx.setLineDash([6, 4]);
    ctx.beginPath();
    for (var o = 0; o < n; o++) {
      if (!Number.isFinite(orig[o])) continue;
      var ox = xFor(o);
      var oy = yFor(orig[o]);
      if (!Number.isFinite(orig[o - 1])) ctx.moveTo(ox, oy);
      else ctx.lineTo(ox, oy);
    }
    ctx.stroke();
    ctx.restore();

    // Disaggregated Base Load (solid primary line)
    ctx.save();
    ctx.strokeStyle = "#0284c7";
    ctx.lineWidth = 2.2;
    ctx.beginPath();
    for (var d = 0; d < n; d++) {
      if (!Number.isFinite(disagg[d])) continue;
      var dx = xFor(d);
      var dy = yFor(disagg[d]);
      if (!Number.isFinite(disagg[d - 1])) ctx.moveTo(dx, dy);
      else ctx.lineTo(dx, dy);
    }
    ctx.stroke();
    ctx.restore();

    // Clamped step markers (where P_der_uncoord(t) > P_orig(t) -> Load clamped at 0 kW)
    if (clamped.length > 0) {
      ctx.save();
      ctx.fillStyle = "#dc2626";
      var yZero = yFor(0);
      for (var c = 0; c < clamped.length; c++) {
        var cIdx = clamped[c];
        if (cIdx >= 0 && cIdx < n) {
          ctx.beginPath();
          ctx.arc(xFor(cIdx), yZero - 2, 2.7, 0, Math.PI * 2);
          ctx.fill();
        }
      }
      ctx.restore();
    }

    // Legend strip
    var lx = padL;
    ctx.font = "600 11px -apple-system, BlinkMacSystemFont, sans-serif";

    // Dashed legend item: Original
    ctx.save();
    ctx.strokeStyle = "#334155";
    ctx.lineWidth = 2;
    ctx.setLineDash([4, 3]);
    ctx.beginPath();
    ctx.moveTo(lx, 11);
    ctx.lineTo(lx + 14, 11);
    ctx.stroke();
    ctx.restore();
    ctx.fillStyle = "#1e293b";
    var lbl1 = "Original Load (kW)";
    ctx.fillText(lbl1, lx + 18, 14);
    lx += ctx.measureText(lbl1).width + 30;

    // Solid legend item: Disaggregated Base
    ctx.fillStyle = "#0284c7";
    ctx.fillRect(lx, 9.5, 14, 3);
    ctx.fillStyle = "#1e293b";
    var lbl2 = "Disagg Base Load (kW)";
    ctx.fillText(lbl2, lx + 18, 14);
    lx += ctx.measureText(lbl2).width + 30;

    // Shaded band legend item: Subtracted DHW + Appliances
    ctx.fillStyle = "rgba(245, 158, 11, 0.45)";
    ctx.fillRect(lx, 6, 13, 10);
    ctx.fillStyle = "#1e293b";
    var lbl3 = "Subtracted DHW + Appliances";
    ctx.fillText(lbl3, lx + 17, 14);
    lx += ctx.measureText(lbl3).width + 28;

    if (clamped.length > 0 && lx + 95 < w) {
      ctx.fillStyle = "#dc2626";
      ctx.beginPath();
      ctx.arc(lx + 4, 11, 3.2, 0, Math.PI * 2);
      ctx.fill();
      ctx.fillStyle = "#991b1b";
      ctx.fillText("Clamped (" + clamped.length + ")", lx + 11, 14);
    }
  }

  // Companion bar + appliance timeline strip for Hot-Water Draws (gal / 5-min) and CW/DW/Dryer events.
  function drawHouseDHWStrip(canvasId, preview) {
    var canvas = document.getElementById(canvasId);
    if (!canvas || !preview) return;
    var parent = canvas.parentElement;
    var rect = parent ? parent.getBoundingClientRect() : { width: 640, height: 115 };
    var dpr = window.devicePixelRatio || 1;
    var w = Math.max(300, rect.width || 640);
    var h = Math.max(96, rect.height || 115);
    canvas.width = Math.floor(w * dpr);
    canvas.height = Math.floor(h * dpr);
    var ctx = canvas.getContext("2d");
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.clearRect(0, 0, w, h);

    var hotGal = preview.hot_volume_gal || [];
    var events = preview.appliance_events || [];
    var n = hotGal.length;
    if (!n) return;

    var maxGal = 0.5;
    for (var i = 0; i < n; i++) {
      if (Number.isFinite(hotGal[i]) && hotGal[i] > maxGal) maxGal = hotGal[i];
    }
    maxGal *= 1.15;

    var padL = 54, padR = 18, padT = 18, laneH = 22, padB = 18;
    var barAreaH = Math.max(34, h - padT - laneH - padB - 6);
    var plotW = Math.max(60, w - padL - padR);

    function xFor(idx) {
      if (n <= 1) return padL;
      return padL + (idx / n) * plotW;
    }

    // Header label
    ctx.fillStyle = "#475569";
    ctx.font = "600 10.5px -apple-system, BlinkMacSystemFont, sans-serif";
    var mainsAvg = Number.isFinite(preview.summary?.mean_mains_temp_f) ? preview.summary.mean_mains_temp_f.toFixed(1) : "N/A";
    ctx.fillText("Hot-Water Draws (gal / 5-min) · Mains " + mainsAvg + " °F", padL, 12);

    // Baseline for bars
    var barBaseY = padT + barAreaH;
    ctx.strokeStyle = "#cbd5e1";
    ctx.lineWidth = 1;
    ctx.beginPath();
    ctx.moveTo(padL, barBaseY);
    ctx.lineTo(padL + plotW, barBaseY);
    ctx.stroke();

    ctx.fillStyle = "#64748b";
    ctx.font = "10px ui-monospace, SFMono-Regular, Menlo, monospace";
    ctx.fillText(maxGal.toFixed(1) + "g", 8, padT + 8);
    ctx.fillText("0.0g", 8, barBaseY);

    // Draw hot-water volume bars
    var barW = Math.max(1.5, plotW / n);
    ctx.fillStyle = "#0ea5e9";
    for (var j = 0; j < n; j++) {
      var g = hotGal[j];
      if (!Number.isFinite(g) || g <= 0) continue;
      var bh = Math.max(1.5, (g / maxGal) * barAreaH);
      ctx.fillRect(xFor(j), barBaseY - bh, barW, bh);
    }

    // Appliance timeline lane underneath bars
    var laneY = barBaseY + 6;
    ctx.fillStyle = "#f1f5f9";
    ctx.fillRect(padL, laneY, plotW, laneH);
    ctx.fillStyle = "#64748b";
    ctx.font = "600 9.5px ui-monospace, SFMono-Regular, Menlo, monospace";
    ctx.fillText("CYCLES", 6, laneY + 14);

    var roleColors = {
      cw: "#2563eb",
      dw: "#0d9488",
      dryer: "#d97706"
    };
    events.forEach(function (ev) {
      var st = Math.max(0, ev.start_step || 0);
      var en = Math.min(n, Math.max(st + 1, ev.end_step || (st + 1)));
      var bx = xFor(st);
      var bw = Math.max(5, xFor(en) - bx);
      var col = roleColors[ev.device] || "#6366f1";
      ctx.fillStyle = col;
      ctx.fillRect(bx, laneY + 3, bw, laneH - 6);
      if (bw >= 24) {
        ctx.fillStyle = "#ffffff";
        ctx.font = "600 9.5px -apple-system, sans-serif";
        ctx.fillText(String(ev.device).toUpperCase(), bx + 3, laneY + 14);
      }
    });

    // Time ticks under lane
    var stepSec = preview.step_seconds || 300;
    var stride = Math.max(1, Math.round(10800 / stepSec));
    ctx.fillStyle = "#64748b";
    ctx.font = "10px ui-monospace, SFMono-Regular, Menlo, monospace";
    for (var xi = 0; xi < n; xi += stride) {
      ctx.fillText(formatStepClock(xi, stepSec), xFor(xi) - 12, laneY + laneH + 12);
    }
  }

  // A preview is a read-only snapshot. It includes disabled editor values
  // during a live run and never enables or submits a mutation control.
  function housePreview(box, form) {
    let revision = 0, controller = null, selected = "";
    box.setAttribute("aria-live", "polite");
    function invalidate() {
      ++revision;
      controller?.abort();
      controller = null;
      selected = "";
      for (const parent of charts.keys()) {
        if (box.contains(parent)) {
          observer.unobserve(parent);
          charts.delete(parent);
        }
      }
      box.classList.remove("notice", "notice-warn");
      box.replaceChildren();
    }
    function snapshot(houseID, regen) {
      const body = new URLSearchParams({ house_id: houseID, regen_seed: regen ? "1" : "0" });
      if (form) {
        for (const field of form.elements) {
          if (!field.name || field.name === "house_id" || field.type === "submit" ||
              (field.type === "checkbox" && !field.checked)) continue;
          body.set(field.name, field.value);
        }
      }
      return body;
    }
    async function request({houseID, dss, topology, regen = false}) {
      invalidate();
      const id = (form ? form.elements.house_id.value : houseID).trim();
      if (!id) {
        box.textContent = "Select a house to preview.";
        return;
      }
      selected = id;
      const ticket = String(revision);
      const current = () => ticket === String(revision) && selected === id &&
        (!form || form.elements.house_id.value.trim() === id);
      const body = snapshot(id, regen);
      body.set("form_revision", ticket);
      if (!form) {
        body.set("topology", topology);
        body.set("dss", dss);
      }
      controller = new AbortController();
      box.textContent = "Generating profile for " + id + "…";
      try {
        const response = await fetch("/ui/partials/ders/profile-preview", {
          method: "POST", body, signal: controller.signal
        });
        const html = await response.text();
        if (!current()) return;
        if (!response.ok) throw new Error(new DOMParser().parseFromString(html, "text/html").body.textContent.trim() || response.statusText);
        const fragment = new DOMParser().parseFromString(html, "text/html").getElementById("house-profile-preview-inner");
        if (!fragment?.dataset.preview) throw new Error(fragment?.textContent.trim() || "Invalid preview");
        const pv = JSON.parse(fragment.dataset.preview);
        if (pv.house_id !== id || pv.form_revision !== ticket) throw new Error("Preview identity mismatch");
        fragment.removeAttribute("data-preview");
        box.replaceChildren(fragment);
        window.EGoTCharts.drawHouseDisaggChart("canvas-house-disagg", pv);
        window.EGoTCharts.drawHouseDHWStrip("canvas-house-dhw-strip", pv);
        if (form && regen && Number.isInteger(pv.dhw_profile?.seed)) {
          form.elements.seed.value = String(pv.dhw_profile.seed);
        }
      } catch (err) {
        if (current() && err.name !== "AbortError") {
          box.classList.add("notice", "notice-warn");
          box.textContent = "Preview failed — " + err.message + " ";
          const retry = document.createElement("button");
          retry.type = "button";
          retry.className = "btn btn-sm";
          retry.textContent = "Retry";
          retry.addEventListener("click", () => request({houseID, dss, topology, regen}));
          box.append(retry);
        }
      }
    }
    if (form) {
      form.addEventListener("input", invalidate);
      form.addEventListener("change", invalidate);
    }
    window.addEventListener("pagehide", invalidate);
    return {request, invalidate};
  }

  window.EGoTCharts = {
    housePreview,
    drawLineChart: observe(drawLineChart),
    drawHouseDisaggChart: observe(drawHouseDisaggChart),
    drawHouseDHWStrip: observe(drawHouseDHWStrip)
  };
})();

