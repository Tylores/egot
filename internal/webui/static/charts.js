// Lightweight zero-dependency HTML5 <canvas> time-series line/bar chart renderer
// for Run Details (/ui/runs/{runID}) and Baseline vs. Service Comparison (/ui/compare).
(function () {
  "use strict";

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
    var refLines = cfg.refLines || [];

    var allVals = [];
    series.forEach(function (s) {
      (s.values || []).forEach(function (v) {
        if (v !== null && v !== undefined && !isNaN(v)) allVals.push(v);
      });
    });
    refLines.forEach(function (rl) {
      allVals.push(rl.value);
    });

    if (!labels.length || !allVals.length) {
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
        var px = xFor(i);
        var py = yFor(vals[i]);
        if (i === 0) ctx.moveTo(px, py);
        else ctx.lineTo(px, py);
      }
      ctx.stroke();

      if (vals.length <= 36) {
        ctx.setLineDash([]);
        ctx.fillStyle = s.color || "#0284c7";
        for (var j = 0; j < vals.length; j++) {
          ctx.beginPath();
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

  window.EGoTCharts = { drawLineChart: drawLineChart };
})();
