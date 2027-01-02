// High-scale HTML5 <canvas> distribution feeder topology viewer (1,000-5,000+ SMART-DS buses).
// Supports pan/zoom, spatial grid hit-testing, primary/secondary toggle, DER density heatmap
// coloring (highlighting peer-effect lateral hotspots), per-unit voltage coloring, DER markers,
// and deterministic hierarchical BFS layout when BusCoords are absent.
(function () {
  "use strict";

  function puToColor(pu) {
    if (!Number.isFinite(pu)) {
      return "#64748b"; // neutral slate when unsolved
    }
    // Piecewise linear interpolation: 0.94 (amber #d97706) -> 1.00 (teal #0d9488) -> 1.06 (crimson #dc2626)
    var clamped = Math.max(0.94, Math.min(1.06, pu));
    if (clamped <= 1.0) {
      var t = (clamped - 0.94) / 0.06;
      return lerpRGB([217, 119, 6], [13, 148, 136], t);
    }
    var t2 = (clamped - 1.0) / 0.06;
    return lerpRGB([13, 148, 136], [220, 38, 38], t2);
  }

  function densityToColor(derCount, derKW, maxKW, isSecondary) {
    if (!derCount || derCount <= 0) {
      return isSecondary ? "#94a3b8" : "#475569";
    }
    var kwScale = Math.max(maxKW || 20, 15);
    var normCount = Math.min(1.0, derCount / 5.0);
    var normKW = Math.min(1.0, (derKW || 0) / kwScale);
    var t = Math.max(0.05, Math.min(1.0, 0.5 * normCount + 0.5 * normKW));
    if (t <= 0.5) {
      // Sky blue (#0ea5e9) -> Amber (#f59e0b)
      return lerpRGB([14, 165, 233], [245, 158, 11], t / 0.5);
    }
    // Amber (#f59e0b) -> Crimson (#dc2626) hotspot
    return lerpRGB([245, 158, 11], [220, 38, 38], (t - 0.5) / 0.5);
  }

  function lerpRGB(a, b, t) {
    var r = Math.round(a[0] + (b[0] - a[0]) * t);
    var g = Math.round(a[1] + (b[1] - a[1]) * t);
    var bl = Math.round(a[2] + (b[2] - a[2]) * t);
    return "rgb(" + r + "," + g + "," + bl + ")";
  }

  function computeFallbackLayout(buses, branches) {
    var adj = Object.create(null);
    buses.forEach(function (b) {
      adj[b.id.toLowerCase()] = [];
    });
    branches.forEach(function (e) {
      var u = e.from.toLowerCase();
      var v = e.to.toLowerCase();
      if (adj[u] && adj[v]) {
        adj[u].push(v);
        adj[v].push(u);
      }
    });

    // Pick root: "sourcebus" or highest kVBase bus.
    var root = buses.length ? buses[0].id.toLowerCase() : null;
    var bestKV = -1;
    buses.forEach(function (b) {
      var id = b.id.toLowerCase();
      if (id === "sourcebus") {
        root = id;
        bestKV = 1e9;
      } else if (b.kv_base > bestKV) {
        bestKV = b.kv_base;
        root = id;
      }
    });

    var depth = Object.create(null);
    var layers = [];
    var visited = Object.create(null);

    function bfsFrom(start) {
      visited[start] = true;
      depth[start] = 0;
      const queue = [start];
      for (let head = 0; head < queue.length; head++) {
        var cur = queue[head];
        var d = depth[cur];
        if (!layers[d]) layers[d] = [];
        layers[d].push(cur);
        var nbrs = adj[cur] || [];
        for (var i = 0; i < nbrs.length; i++) {
          var nxt = nbrs[i];
          if (!visited[nxt]) {
            visited[nxt] = true;
            depth[nxt] = d + 1;
            queue.push(nxt);
          }
        }
      }
    }

    if (root) bfsFrom(root);
    buses.forEach(function (b) {
      var id = b.id.toLowerCase();
      if (!visited[id]) bfsFrom(id);
    });

    var coords = Object.create(null);
    for (var lvl = 0; lvl < layers.length; lvl++) {
      var row = layers[lvl] || [];
      for (var j = 0; j < row.length; j++) {
        var yOffset = (j - (row.length - 1) / 2) * 90;
        coords[row[j]] = { x: lvl * 160, y: yOffset };
      }
    }
    return coords;
  }

  function initFeederCanvas(opts) {
    var canvas = document.getElementById(opts.canvasId);
    if (!canvas) return null;
    var tooltip = document.getElementById(opts.tooltipId);
    var ctx = canvas.getContext("2d");

    var state = {
      graph: null,
      fitted: 1,
      dirty: true,
      frame: null,
      maxBusDERKW: 20,
      nodes: [],
      nodeByKey: {},
      edges: [],
      filterMode: "all", // "all", "primary", "secondary"
      colorMode: opts.initialColorMode || "der_density", // "der_density" | "voltage"
      showDERs: true,
      selectedBusKey: null,
      hoverNode: null,
      scale: 1,
      offsetX: 0,
      offsetY: 0,
      dragging: false,
      dragMoved: false,
      lastX: 0,
      lastY: 0,
      grid: {},
      cellSize: 28,
    };

    function resizeCanvas() {
      var rect = canvas.parentElement.getBoundingClientRect();
      var dpr = window.devicePixelRatio || 1;
      canvas.width = Math.max(300, Math.floor(rect.width * dpr));
      canvas.height = Math.max(300, Math.floor(rect.height * dpr));
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      fitView();
    }

    function setData(graph) {
      state.graph = graph;
      state.maxBusDERKW = 15;
      state.selectedBusKey = state.hoverNode = null;
      const buses = graph?.buses || [];
      const branches = graph?.branches || [];
      const located = b => b.has_coord && Number.isFinite(b.x) && Number.isFinite(b.y);
      const missing = buses.filter(b => !located(b));
      const fallback = missing.length ? computeFallbackLayout(buses, branches) : null;
      // Normalize synthetic coordinates into the measured extent, retaining
      // the aspect ratio of each layout. Never mix raw BFS units with degrees.
      function bounds(points) {
        let x0 = Infinity, x1 = -Infinity, y0 = Infinity, y1 = -Infinity;
        for (const {x, y} of points) {
          x0 = Math.min(x0, x); x1 = Math.max(x1, x);
          y0 = Math.min(y0, y); y1 = Math.max(y1, y);
        }
        return {x: (x0+x1)/2, y: (y0+y1)/2, span: Math.max(x1-x0, y1-y0) || 1};
      }
      const real = missing.length < buses.length ? bounds(buses.filter(located)) : null;
      const virtual = fallback && bounds(missing.map(b => fallback[b.id.toLowerCase()]));
      state.nodes = [];
      state.nodeByKey = Object.create(null);
      buses.forEach(function (b) {
        const key = b.id.toLowerCase();
        const pos = located(b) ? b : fallback[key];
        const extent = located(b) ? real : virtual;
        // Give unmapped buses their own band so fallback nodes cannot
        // obscure measured ones, even when both sets contain one bus.
        const wx = (pos.x - extent.x) / extent.span + (!located(b) && real ? 1.1 : 0);
        const wy = (pos.y - extent.y) / extent.span * (located(b) ? -1 : 1);
        const derCount = b.der_count || 0;
        const derKW = b.der_kw || 0;
        if (derKW > state.maxBusDERKW) state.maxBusDERKW = derKW;

        var node = {
          key: key,
          id: b.id,
          wx: wx,
          wy: wy,
          sx: 0,
          sy: 0,
          kv_base: b.kv_base,
          is_secondary: !!b.is_secondary,
          pu: b.pu,
          has_coord: !!b.has_coord,
          lateral_id: b.lateral_id || "",
          der_count: derCount,
          der_kw: Math.round(derKW * 100) / 100,

        };
        state.nodes.push(node);
        state.nodeByKey[key] = node;
      });

      state.edges = [];
      branches.forEach(function (br) {
        var u = state.nodeByKey[br.from.toLowerCase()];
        var v = state.nodeByKey[br.to.toLowerCase()];
        if (u && v) {
          state.edges.push({ name: br.name, u: u, v: v, kind: br.kind });
        }
      });

      fitView();
    }

    function isNodeVisible(n) {
      if (state.filterMode === "primary") return !n.is_secondary;
      if (state.filterMode === "secondary") return n.is_secondary;
      return true;
    }

    function fitView() {
      var vis = state.nodes.filter(isNodeVisible);
      state.dirty = true;
      const empty = document.getElementById("canvas-empty");
      if (empty) empty.hidden = vis.length > 0;
      state.empty = !vis.length;
      var rect = canvas.parentElement.getBoundingClientRect();
      var w = rect.width;
      var h = rect.height;
      if (!vis.length) {
        state.scale = state.fitted = 1;
        state.offsetX = w / 2;
        state.offsetY = h / 2;
        render();
        return;
      }

      var minX = Infinity, maxX = -Infinity, minY = Infinity, maxY = -Infinity;
      vis.forEach(function (n) {
        if (n.wx < minX) minX = n.wx;
        if (n.wx > maxX) maxX = n.wx;
        if (n.wy < minY) minY = n.wy;
        if (n.wy > maxY) maxY = n.wy;
      });

      var spanX = Math.max(1e-6, maxX - minX);
      var spanY = Math.max(1e-6, maxY - minY);
      var pad = 54;
      var sx = (w - pad * 2) / spanX;
      var sy = (h - pad * 2) / spanY;
      state.scale = Math.min(sx, sy);
      if (!Number.isFinite(state.scale) || state.scale <= 0 || vis.length === 1) state.scale = 1;
      state.fitted = state.scale;

      var cx = (minX + maxX) / 2;
      var cy = (minY + maxY) / 2;
      state.offsetX = w / 2 - cx * state.scale;
      state.offsetY = h / 2 - cy * state.scale;
      render();
    }

    function rebuildSpatialIndex() {
      state.grid = {};
      var cs = state.cellSize;
      for (var i = 0; i < state.nodes.length; i++) {
        var n = state.nodes[i];
        if (!isNodeVisible(n)) continue;
        var gx = Math.floor(n.sx / cs);
        var gy = Math.floor(n.sy / cs);
        var k = gx + ":" + gy;
        if (!state.grid[k]) state.grid[k] = [];
        state.grid[k].push(n);
      }
    }

    function project() {
      if (!state.dirty) return;
      state.dirty = false;
      for (const n of state.nodes) {
        n.sx = n.wx * state.scale + state.offsetX;
        n.sy = n.wy * state.scale + state.offsetY;
      }
      rebuildSpatialIndex();
    }

    function hitTest(mx, my) {
      project();
      var cs = state.cellSize;
      var gx = Math.floor(mx / cs);
      var gy = Math.floor(my / cs);
      var best = null;
      var bestDist2 = 14 * 14;
      for (var dx = -1; dx <= 1; dx++) {
        for (var dy = -1; dy <= 1; dy++) {
          var bucket = state.grid[(gx + dx) + ":" + (gy + dy)];
          if (!bucket) continue;
          for (var i = 0; i < bucket.length; i++) {
            var n = bucket[i];
            var d2 = (n.sx - mx) * (n.sx - mx) + (n.sy - my) * (n.sy - my);
            if (d2 <= bestDist2) {
              bestDist2 = d2;
              best = n;
            }
          }
        }
      }
      return best;
    }

    function render() {
      if (state.frame === null) state.frame = requestAnimationFrame(paint);
    }

    function paint() {
      state.frame = null;
      canvas.dataset.zoom = String(state.scale / state.fitted);
      var rect = canvas.parentElement.getBoundingClientRect();
      var w = rect.width;
      var h = rect.height;
      ctx.clearRect(0, 0, w, h);

      if (state.empty) return;
      project();

      // Draw branches
      ctx.lineWidth = 1.35;
      for (var e = 0; e < state.edges.length; e++) {
        var edge = state.edges[e];
        if (!isNodeVisible(edge.u) && !isNodeVisible(edge.v)) continue;
        ctx.beginPath();
        if (edge.kind === "transformer") {
          ctx.strokeStyle = "#0284c7";
          ctx.setLineDash([4, 3]);
          ctx.lineWidth = 1.8;
        } else {
          ctx.strokeStyle = "rgba(100, 116, 139, 0.44)";
          ctx.setLineDash([]);
          ctx.lineWidth = 1.25;
        }
        ctx.moveTo(edge.u.sx, edge.u.sy);
        ctx.lineTo(edge.v.sx, edge.v.sy);
        ctx.stroke();
      }
      ctx.setLineDash([]);

      var manyNodes = state.nodes.length > 400;
      var baseR = manyNodes ? 3.2 : 5.5;

      // Draw buses
      for (var j = 0; j < state.nodes.length; j++) {
        var n = state.nodes[j];
        if (!isNodeVisible(n)) continue;
        if (n.sx < -24 || n.sx > w + 24 || n.sy < -24 || n.sy > h + 24) continue;

        var hasDER = n.der_count > 0;
        var r = n.is_secondary ? baseR * 0.9 : baseR * 1.08;
        if (hasDER && state.showDERs) {
          r += Math.min(4.5, 1.4 + n.der_count * 0.65);
        }
        if (state.selectedBusKey === n.key || state.hoverNode === n) r += 2.5;

        // Soft peer-effect hotspot halo in DER density mode
        if (state.colorMode === "der_density" && state.showDERs && n.der_count >= 3) {
          ctx.beginPath();
          ctx.fillStyle = n.der_count >= 4 ? "rgba(220, 38, 38, 0.16)" : "rgba(245, 158, 11, 0.16)";
          ctx.arc(n.sx, n.sy, r + 5.5, 0, Math.PI * 2);
          ctx.fill();
        }

        ctx.beginPath();
        if (state.colorMode === "voltage") {
          ctx.fillStyle = puToColor(n.pu);
        } else {
          ctx.fillStyle = densityToColor(n.der_count, n.der_kw, state.maxBusDERKW, n.is_secondary);
        }
        ctx.arc(n.sx, n.sy, r, 0, Math.PI * 2);
        ctx.fill();

        if (state.selectedBusKey === n.key) {
          ctx.lineWidth = 2.6;
          ctx.strokeStyle = "#0284c7";
          ctx.stroke();
        } else if (hasDER && state.showDERs) {
          ctx.lineWidth = 1.6;
          ctx.strokeStyle = "#0f172a";
          ctx.stroke();
        }

        if (!manyNodes || state.selectedBusKey === n.key || state.hoverNode === n) {
          ctx.fillStyle = "#0f172a";
          ctx.font = "600 11px -apple-system, BlinkMacSystemFont, sans-serif";
          ctx.fillText(n.id, n.sx + r + 4, n.sy + 3.5);
        }
      }
    }

    canvas.addEventListener("mousedown", function (ev) {
      state.dragging = true;
      state.dragMoved = false;
      state.downX = ev.clientX;
      state.downY = ev.clientY;
      state.lastX = ev.clientX;
      state.lastY = ev.clientY;
    });

    window.addEventListener("mouseup", function () {
      state.dragging = false;
    });

    canvas.addEventListener("mousemove", function (ev) {
      var rect = canvas.getBoundingClientRect();
      var mx = ev.clientX - rect.left;
      var my = ev.clientY - rect.top;

      if (state.dragging) {
        var dx = ev.clientX - state.lastX;
        var dy = ev.clientY - state.lastY;
        if (Math.hypot(ev.clientX - state.downX, ev.clientY - state.downY) > 3) state.dragMoved = true;
        if (!state.dragMoved) return;
        state.dirty = true;
        state.offsetX += dx;
        state.offsetY += dy;
        state.lastX = ev.clientX;
        state.lastY = ev.clientY;
        render();
        return;
      }

      var hit = hitTest(mx, my);
      if (hit !== state.hoverNode) {
        state.hoverNode = hit;
        render();
      }
      if (tooltip) {
        if (hit) {
          var puStr = hit.pu !== null && hit.pu !== undefined ? hit.pu.toFixed(4) + " pu" : "unsolved";
          var tier = hit.is_secondary ? "Secondary" : "Primary";
          var derInfo = hit.der_count ? (" · " + hit.der_count + " DER (" + hit.der_kw.toFixed(1) + " kW)") : " · 0 DERs";
          var latInfo = hit.lateral_id ? (" · " + hit.lateral_id) : "";
          tooltip.style.display = "block";
          tooltip.style.left = Math.min(rect.width - 240, mx + 12) + "px";
          tooltip.style.top = Math.max(8, my - 34) + "px";
          tooltip.textContent = hit.id + " · " + tier + " (" + hit.kv_base + " kV)" + latInfo + derInfo + " · " + puStr;
        } else {
          tooltip.style.display = "none";
        }
      }
    });

    canvas.addEventListener("mouseleave", function () {
      if (tooltip) tooltip.style.display = "none";
    });

    canvas.addEventListener("click", function (ev) {
      if (state.dragMoved) return;
      var rect = canvas.getBoundingClientRect();
      var hit = hitTest(ev.clientX - rect.left, ev.clientY - rect.top);
      if (hit) {
        state.selectedBusKey = hit.key;
        render();
        if (typeof opts.onSelectBus === "function") {
          opts.onSelectBus(hit);
        }
      }
    });

    canvas.addEventListener("wheel", function (ev) {
      ev.preventDefault();
      var rect = canvas.getBoundingClientRect();
      var mx = ev.clientX - rect.left;
      var my = ev.clientY - rect.top;
      var factor = ev.deltaY < 0 ? 1.16 : 1 / 1.16;
      const nextScale = Math.max(state.fitted / 4, Math.min(state.fitted * 64, state.scale * factor));
      if (state.empty || nextScale === state.scale) return;
      state.dirty = true;
      state.offsetX = mx - ((mx - state.offsetX) / state.scale) * nextScale;
      state.offsetY = my - ((my - state.offsetY) / state.scale) * nextScale;
      state.scale = nextScale;
      render();
    }, { passive: false });

    window.addEventListener("resize", resizeCanvas);
    new ResizeObserver(resizeCanvas).observe(canvas.parentElement);

    return {
      setData: setData,
      fitView: fitView,
      setFilterMode: function (mode) {
        state.filterMode = mode;
        fitView();
      },
      setColorMode: function (mode) {
        state.colorMode = mode === "voltage" ? "voltage" : "der_density";
        render();
      },
      setShowDERs: function (flag) {
        state.showDERs = !!flag;
        render();
      },
      focusBus: function (busQuery) {
        if (!busQuery) return false;
        var q = busQuery.trim().toLowerCase();
        var target = state.nodeByKey[q];
        if (!target) {
          for (var i = 0; i < state.nodes.length; i++) {
            if (state.nodes[i].key.indexOf(q) !== -1) {
              target = state.nodes[i];
              break;
            }
          }
        }
        if (!target) return false;
        var rect = canvas.parentElement.getBoundingClientRect();
        if (!isNodeVisible(target)) return false;
        state.dirty = true;
        state.selectedBusKey = target.key;
        state.offsetX = rect.width / 2 - target.wx * state.scale;
        state.offsetY = rect.height / 2 - target.wy * state.scale;
        render();
        if (typeof opts.onSelectBus === "function") opts.onSelectBus(target);
        return true;
      },
    };
  }

  window.EGoTFeederCanvas = { init: initFeederCanvas };
})();
