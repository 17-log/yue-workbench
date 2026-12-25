"use strict";

/*
 * YUE AI Workbench — Zero-Dependency CSP-Safe HiDPI Canvas Chart Engine
 * Strictly compliant with CSP: default-src 'self'; script-src 'self'; style-src 'self'
 * - ZERO inline style attributes, ZERO DOM style mutations, ZERO external CDN links.
 * - Reads live CSS custom properties via getComputedStyle(document.documentElement)
 *   so Warm Paper / Deep Teal-Blue and Dark Obsidian themes redraw cleanly on toggle.
 * - Hover tooltips are rendered directly onto the HiDPI canvas.
 */

(function initYUECharts(global) {
  const registry = new WeakMap();
  const activeCanvases = new Set();

  function cssVar(name, fallback) {
    const val = getComputedStyle(document.documentElement).getPropertyValue(name).trim();
    return val || fallback;
  }

  function palette() {
    return {
      text: cssVar("--ink", "#17252e"),
      muted: cssVar("--chart-axis", "#5a6c76"),
      grid: cssVar("--chart-grid", "rgba(148,163,184,0.22)"),
      surface: cssVar("--paper", "#ffffff"),
      ringTrack: cssVar("--chart-track", "rgba(148,163,184,0.18)"),
      tipBg: cssVar("--chart-tip-bg", "#0f1f28"),
      tipBorder: cssVar("--chart-tip-border", "rgba(148,163,184,0.28)"),
      tipInk: cssVar("--chart-tip-ink", "#f2f5f7"),
      tipMuted: cssVar("--chart-tip-muted", "#93a6b4"),
      input: cssVar("--chart-input", "#0e7490"),
      output: cssVar("--chart-output", "#059669"),
      cacheCreate: cssVar("--chart-cache-create", "#d97706"),
      cacheRead: cssVar("--chart-cache-read", "#2563eb"),
      hitRate: cssVar("--chart-hit-rate", "#7c3aed"),
      ok: cssVar("--status-ok", "#059669"),
      warn: cssVar("--status-warn", "#d97706"),
      bad: cssVar("--status-bad", "#dc2626"),
      idle: cssVar("--chart-idle", "rgba(148,163,184,0.24)"),
      slices: [
        cssVar("--chart-slice-0", "#0e7490"),
        cssVar("--chart-slice-1", "#2563eb"),
        cssVar("--chart-slice-2", "#d97706"),
        cssVar("--chart-slice-3", "#059669"),
        cssVar("--chart-slice-4", "#7c3aed"),
        cssVar("--chart-slice-5", "#e11d48"),
        cssVar("--chart-slice-6", "#4f46e5"),
        cssVar("--chart-slice-7", "#0891b2")
      ]
    };
  }

  function prepareCanvas(canvas, fallbackW, fallbackH) {
    const rect = canvas.getBoundingClientRect();
    const w = Math.max(120, Math.round(rect.width || canvas.clientWidth || fallbackW));
    const h = Math.max(24, Math.round(rect.height || canvas.clientHeight || fallbackH));
    const dpr = Math.min(2, window.devicePixelRatio || 1);
    const targetW = Math.round(w * dpr);
    const targetH = Math.round(h * dpr);
    if (canvas.width !== targetW || canvas.height !== targetH) {
      canvas.width = targetW;
      canvas.height = targetH;
    }
    const ctx = canvas.getContext("2d");
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    ctx.clearRect(0, 0, w, h);
    return {ctx, w, h};
  }

  function drawRoundedRect(ctx, x, y, w, h, r) {
    const rad = Math.min(r, w / 2, h / 2);
    ctx.beginPath();
    ctx.moveTo(x + rad, y);
    ctx.arcTo(x + w, y, x + w, y + h, rad);
    ctx.arcTo(x + w, y + h, x, y + h, rad);
    ctx.arcTo(x, y + h, x, y, rad);
    ctx.arcTo(x, y, x + w, y, rad);
    ctx.closePath();
  }

  function drawTooltipBox(ctx, canvasW, canvasH, anchorX, anchorY, title, lines, pal) {
    ctx.save();
    ctx.font = "600 11.5px Inter, system-ui, sans-serif";
    let maxW = title ? ctx.measureText(title).width : 0;
    ctx.font = "500 11px Inter, system-ui, sans-serif";
    for (const line of lines) {
      const lw = ctx.measureText(line.text).width + (line.color ? 14 : 0);
      if (lw > maxW) maxW = lw;
    }
    const padX = 10;
    const padY = 8;
    const lineH = 16;
    const boxW = Math.min(canvasW - 12, Math.max(110, Math.ceil(maxW + padX * 2)));
    const boxH = padY * 2 + (title ? 17 : 0) + lines.length * lineH;

    let bx = anchorX + 12;
    if (bx + boxW > canvasW - 6) bx = anchorX - boxW - 12;
    if (bx < 6) bx = Math.max(6, (canvasW - boxW) / 2);
    let by = anchorY - boxH / 2;
    if (by < 6) by = 6;
    if (by + boxH > canvasH - 6) by = Math.max(6, canvasH - boxH - 6);

    ctx.shadowColor = "rgba(0, 0, 0, 0.25)";
    ctx.shadowBlur = 12;
    ctx.shadowOffsetY = 4;
    drawRoundedRect(ctx, bx, by, boxW, boxH, 8);
    ctx.fillStyle = pal.tipBg;
    ctx.fill();
    ctx.shadowBlur = 0;
    ctx.shadowOffsetY = 0;
    ctx.strokeStyle = pal.tipBorder;
    ctx.lineWidth = 1;
    ctx.stroke();

    let cy = by + padY;
    if (title) {
      ctx.fillStyle = pal.tipInk;
      ctx.font = "600 11.5px Inter, system-ui, sans-serif";
      ctx.textAlign = "left";
      ctx.textBaseline = "top";
      ctx.fillText(truncateText(ctx, title, boxW - padX * 2), bx + padX, cy);
      cy += 17;
    }
    ctx.font = "500 11px Inter, system-ui, sans-serif";
    for (const line of lines) {
      let lx = bx + padX;
      if (line.color) {
        ctx.fillStyle = line.color;
        ctx.beginPath();
        ctx.arc(lx + 4, cy + 6, 3.5, 0, Math.PI * 2);
        ctx.fill();
        lx += 12;
      }
      ctx.fillStyle = line.muted ? pal.tipMuted : pal.tipInk;
      ctx.textAlign = "left";
      ctx.textBaseline = "top";
      ctx.fillText(truncateText(ctx, line.text, boxW - (lx - bx) - padX), lx, cy);
      cy += lineH;
    }
    ctx.restore();
  }

  function truncateText(ctx, text, maxW) {
    const s = String(text || "");
    if (ctx.measureText(s).width <= maxW) return s;
    let lo = 0;
    let hi = s.length;
    while (lo < hi) {
      const mid = Math.ceil((lo + hi) / 2);
      if (ctx.measureText(s.slice(0, mid) + "…").width <= maxW) lo = mid;
      else hi = mid - 1;
    }
    return s.slice(0, Math.max(1, lo)) + "…";
  }

  function bindPointer(canvas, onHover) {
    const prev = registry.get(canvas);
    if (prev && prev.bound) return;
    canvas.addEventListener("pointermove", ev => {
      const entry = registry.get(canvas);
      if (!entry) return;
      const rect = canvas.getBoundingClientRect();
      entry.pointer = {x: ev.clientX - rect.left, y: ev.clientY - rect.top};
      entry.draw();
    });
    canvas.addEventListener("pointerleave", () => {
      const entry = registry.get(canvas);
      if (!entry) return;
      entry.pointer = null;
      entry.draw();
    });
    if (onHover) onHover();
  }

  /* ------------------------------------------------------------------------
   * 1. Donut Chart (Sub2API Model / Group / Endpoint distribution)
   * ------------------------------------------------------------------------ */
  function renderDonutChart(canvas, segments, opts = {}) {
    if (!canvas) return;
    const data = Array.isArray(segments) ? segments.filter(s => Number(s.value || 0) > 0) : [];
    const entry = registry.get(canvas) || {pointer: null, bound: false};

    const draw = () => {
      const pal = palette();
      const {ctx, w, h} = prepareCanvas(canvas, 152, 152);
      const cx = w / 2;
      const cy = h / 2;
      const outerR = Math.max(36, Math.min(w, h) * 0.44);
      const innerR = outerR * 0.56;
      const total = data.reduce((acc, d) => acc + Number(d.value || 0), 0);

      if (total <= 0) {
        ctx.beginPath();
        ctx.arc(cx, cy, (outerR + innerR) / 2, 0, Math.PI * 2);
        ctx.strokeStyle = pal.ringTrack;
        ctx.lineWidth = outerR - innerR;
        ctx.stroke();
        ctx.fillStyle = pal.muted;
        ctx.font = "500 12px Inter, system-ui, sans-serif";
        ctx.textAlign = "center";
        ctx.textBaseline = "middle";
        ctx.fillText(opts.emptyLabel || "0", cx, cy);
        return;
      }

      // Compute slice angles
      let angle = -Math.PI / 2;
      const arcs = data.map((d, idx) => {
        const val = Number(d.value || 0);
        const span = (val / total) * Math.PI * 2;
        const start = angle;
        const end = angle + span;
        angle = end;
        return {
          ...d,
          val,
          pct: (val / total) * 100,
          start,
          end,
          color: d.color || pal.slices[idx % pal.slices.length]
        };
      });

      // Hit test pointer
      let hoverIdx = -1;
      if (entry.pointer) {
        const dx = entry.pointer.x - cx;
        const dy = entry.pointer.y - cy;
        const dist = Math.hypot(dx, dy);
        if (dist >= innerR - 4 && dist <= outerR + 6) {
          let theta = Math.atan2(dy, dx);
          if (theta < -Math.PI / 2) theta += Math.PI * 2;
          for (let i = 0; i < arcs.length; i++) {
            if (theta >= arcs[i].start && theta <= arcs[i].end) {
              hoverIdx = i;
              break;
            }
          }
        }
      }

      const gap = arcs.length > 1 ? 0.018 : 0;
      arcs.forEach((arc, idx) => {
        const isHover = idx === hoverIdx;
        const rOut = isHover ? outerR + 4 : outerR;
        ctx.beginPath();
        ctx.arc(cx, cy, rOut, arc.start + gap / 2, Math.max(arc.start + gap / 2, arc.end - gap / 2));
        ctx.arc(cx, cy, innerR, Math.max(arc.start + gap / 2, arc.end - gap / 2), arc.start + gap / 2, true);
        ctx.closePath();
        ctx.fillStyle = arc.color;
        ctx.globalAlpha = hoverIdx >= 0 && !isHover ? 0.55 : 1;
        ctx.fill();
      });
      ctx.globalAlpha = 1;

      // Center label (show hovered slice or total)
      const activeArc = hoverIdx >= 0 ? arcs[hoverIdx] : null;
      const centerTop = activeArc ? activeArc.pct.toFixed(1) + "%" : (opts.centerValue || "");
      const centerSub = activeArc ? activeArc.label : (opts.centerSub || "");
      if (centerTop) {
        ctx.fillStyle = pal.text;
        ctx.font = "700 14px Inter, system-ui, sans-serif";
        ctx.textAlign = "center";
        ctx.textBaseline = "middle";
        ctx.fillText(truncateText(ctx, centerTop, innerR * 1.75), cx, centerSub ? cy - 7 : cy);
      }
      if (centerSub) {
        ctx.fillStyle = pal.muted;
        ctx.font = "500 10.5px Inter, system-ui, sans-serif";
        ctx.textAlign = "center";
        ctx.textBaseline = "middle";
        ctx.fillText(truncateText(ctx, centerSub, innerR * 1.75), cx, cy + 10);
      }

      if (activeArc && entry.pointer) {
        const fmtVal = opts.formatValue ? opts.formatValue(activeArc.val) : String(activeArc.val);
        drawTooltipBox(ctx, w, h, entry.pointer.x, entry.pointer.y, activeArc.label, [
          {color: activeArc.color, text: `${fmtVal} (${activeArc.pct.toFixed(1)}%)`},
          ...(activeArc.sub ? [{muted: true, text: activeArc.sub}] : [])
        ], pal);
      }
    };

    entry.draw = draw;
    registry.set(canvas, entry);
    activeCanvases.add(canvas);
    if (!entry.bound) {
      bindPointer(canvas);
      entry.bound = true;
    }
    draw();
  }

  /* ------------------------------------------------------------------------
   * 2. Dual-Axis Token Usage Trend + Cache Hit Rate Chart
   * ------------------------------------------------------------------------ */
  function renderDualAxisTrendChart(canvas, series, visibleSeries, opts = {}) {
    if (!canvas) return;
    const pts = Array.isArray(series) ? series : [];
    const visible = visibleSeries instanceof Set
      ? visibleSeries
      : new Set(["input", "output", "cache_creation", "cache_read", "cache_hit_rate"]);
    const entry = registry.get(canvas) || {pointer: null, bound: false};

    const draw = () => {
      const pal = palette();
      const {ctx, w, h} = prepareCanvas(canvas, 560, 230);
      const padL = 56;
      const padR = 44;
      const padT = 16;
      const padB = 30;
      const plotW = Math.max(60, w - padL - padR);
      const plotH = Math.max(60, h - padT - padB);

      if (!pts.length) {
        ctx.fillStyle = pal.muted;
        ctx.font = "500 12.5px Inter, system-ui, sans-serif";
        ctx.textAlign = "center";
        ctx.textBaseline = "middle";
        ctx.fillText(opts.emptyLabel || L("暂无趋势数据", "No trend data"), w / 2, h / 2);
        return;
      }

      const tokenSeriesDefs = [
        {key: "input", label: L("输入", "Input"), color: pal.input, getter: p => Number(p.uncached_input_tokens ?? p.input_tokens ?? 0)},
        {key: "output", label: L("输出", "Output"), color: pal.output, getter: p => Number(p.output_tokens || 0)},
        {key: "cache_creation", label: L("缓存写入", "Cache Creation"), color: pal.cacheCreate, getter: p => Number(p.cache_creation_tokens || 0)},
        {key: "cache_read", label: L("缓存读取", "Cache Read"), color: pal.cacheRead, getter: p => Number(p.cache_read_tokens || 0)}
      ];

      let maxTok = 0;
      for (const p of pts) {
        for (const def of tokenSeriesDefs) {
          if (!visible.has(def.key)) continue;
          const v = def.getter(p);
          if (v > maxTok) maxTok = v;
        }
      }
      if (maxTok <= 0) maxTok = 1000;
      const niceMax = niceCeiling(maxTok);

      const xOf = idx => pts.length === 1 ? padL + plotW / 2 : padL + (idx / (pts.length - 1)) * plotW;
      const yTok = val => padT + plotH - (Math.max(0, val) / niceMax) * plotH;
      const yPct = pct => padT + plotH - (Math.min(100, Math.max(0, pct)) / 100) * plotH;

      // Grid & Left/Right Y axes
      ctx.font = "500 10.5px Inter, system-ui, sans-serif";
      const ticks = [0, 0.25, 0.5, 0.75, 1];
      for (const ratio of ticks) {
        const y = Math.round(padT + plotH - ratio * plotH) + 0.5;
        ctx.beginPath();
        ctx.moveTo(padL, y);
        ctx.lineTo(w - padR, y);
        ctx.strokeStyle = pal.grid;
        ctx.lineWidth = 1;
        ctx.stroke();

        // Left Y label (tokens)
        ctx.fillStyle = pal.muted;
        ctx.textAlign = "right";
        ctx.textBaseline = "middle";
        const tv = niceMax * ratio;
        ctx.fillText(tv === 0 ? "0" : fmtTokAxis(tv), padL - 8, y);

        // Right Y label (Cache Hit Rate %)
        if (visible.has("cache_hit_rate")) {
          ctx.fillStyle = pal.hitRate;
          ctx.textAlign = "left";
          ctx.fillText(Math.round(ratio * 100) + "%", w - padR + 8, y);
        }
      }

      // X-axis labels
      const maxLabels = Math.max(3, Math.floor(plotW / 76));
      const step = Math.max(1, Math.ceil(pts.length / maxLabels));
      ctx.fillStyle = pal.muted;
      ctx.textAlign = "center";
      ctx.textBaseline = "top";
      for (let i = 0; i < pts.length; i++) {
        if (i % step === 0 || i === pts.length - 1) {
          if (i !== pts.length - 1 && pts.length - 1 - i < step * 0.5) continue;
          const lbl = String(pts[i].label || pts[i].bucket || "").slice(-11);
          ctx.fillText(lbl, xOf(i), padT + plotH + 8);
        }
      }

      // Draw token lines + subtle area tint
      for (const def of tokenSeriesDefs) {
        if (!visible.has(def.key)) continue;
        const coords = pts.map((p, i) => ({x: xOf(i), y: yTok(def.getter(p))}));

        // Subtle fill under line
        if (coords.length > 1) {
          ctx.beginPath();
          ctx.moveTo(coords[0].x, padT + plotH);
          coords.forEach(c => ctx.lineTo(c.x, c.y));
          ctx.lineTo(coords[coords.length - 1].x, padT + plotH);
          ctx.closePath();
          ctx.fillStyle = def.color;
          ctx.globalAlpha = 0.08;
          ctx.fill();
          ctx.globalAlpha = 1;
        }

        // Line stroke
        ctx.beginPath();
        coords.forEach((c, idx) => idx === 0 ? ctx.moveTo(c.x, c.y) : ctx.lineTo(c.x, c.y));
        ctx.strokeStyle = def.color;
        ctx.lineWidth = 2;
        ctx.lineJoin = "round";
        ctx.lineCap = "round";
        ctx.stroke();

        // Point dots when sparse
        if (coords.length <= 32) {
          ctx.fillStyle = def.color;
          for (const c of coords) {
            ctx.beginPath();
            ctx.arc(c.x, c.y, 2.5, 0, Math.PI * 2);
            ctx.fill();
          }
        }
      }

      // Draw Cache Hit Rate dashed purple line on right axis
      if (visible.has("cache_hit_rate")) {
        const hitCoords = pts.map((p, i) => ({x: xOf(i), y: yPct(Number(p.cache_hit_rate || 0))}));
        ctx.save();
        ctx.beginPath();
        ctx.setLineDash([5, 4]);
        hitCoords.forEach((c, idx) => idx === 0 ? ctx.moveTo(c.x, c.y) : ctx.lineTo(c.x, c.y));
        ctx.strokeStyle = pal.hitRate;
        ctx.lineWidth = 2;
        ctx.stroke();
        ctx.restore();

        if (hitCoords.length <= 36) {
          ctx.fillStyle = pal.hitRate;
          for (const c of hitCoords) {
            ctx.beginPath();
            ctx.arc(c.x, c.y, 2.8, 0, Math.PI * 2);
            ctx.fill();
          }
        }
      }

      // Interactive Hover Crosshair & Tooltip
      if (entry.pointer && entry.pointer.x >= padL - 8 && entry.pointer.x <= w - padR + 8 && entry.pointer.y >= padT && entry.pointer.y <= padT + plotH) {
        let nearest = 0;
        let minDist = Infinity;
        for (let i = 0; i < pts.length; i++) {
          const d = Math.abs(xOf(i) - entry.pointer.x);
          if (d < minDist) { minDist = d; nearest = i; }
        }
        const p = pts[nearest];
        const hx = Math.round(xOf(nearest)) + 0.5;
        ctx.save();
        ctx.beginPath();
        ctx.setLineDash([3, 3]);
        ctx.moveTo(hx, padT);
        ctx.lineTo(hx, padT + plotH);
        ctx.strokeStyle = pal.muted;
        ctx.lineWidth = 1;
        ctx.stroke();
        ctx.restore();

        const tipLines = [];
        for (const def of tokenSeriesDefs) {
          if (!visible.has(def.key)) continue;
          const v = def.getter(p);
          const hy = yTok(v);
          ctx.beginPath();
          ctx.arc(hx, hy, 4.2, 0, Math.PI * 2);
          ctx.fillStyle = def.color;
          ctx.fill();
          ctx.strokeStyle = pal.surface;
          ctx.lineWidth = 1.5;
          ctx.stroke();
          tipLines.push({color: def.color, text: `${def.label}: ${fmtCompactTokens(v)}`});
        }
        if (visible.has("cache_hit_rate")) {
          const hr = Number(p.cache_hit_rate || 0);
          const hy = yPct(hr);
          ctx.beginPath();
          ctx.arc(hx, hy, 4.2, 0, Math.PI * 2);
          ctx.fillStyle = pal.hitRate;
          ctx.fill();
          ctx.strokeStyle = pal.surface;
          ctx.lineWidth = 1.5;
          ctx.stroke();
          tipLines.push({color: pal.hitRate, text: `${L("缓存命中率", "Cache Hit Rate")}: ${hr.toFixed(1)}%`});
        }
        if (p.requests != null) {
          tipLines.push({muted: true, text: `${p.requests} ${L("次", "reqs")} · ${fmtLatency(p.avg_latency_ms)}`});
        }
        drawTooltipBox(ctx, w, h, hx, entry.pointer.y, p.label || p.bucket || "", tipLines, pal);
      }
    };

    entry.draw = draw;
    registry.set(canvas, entry);
    activeCanvases.add(canvas);
    if (!entry.bound) {
      bindPointer(canvas);
      entry.bound = true;
    }
    draw();
  }

  /* ------------------------------------------------------------------------
   * 3. 24-Hour Segmented Uptime Strip (Ops Channel Health Board)
   * ------------------------------------------------------------------------ */
  function renderUptimeStrip(canvas, buckets, opts = {}) {
    if (!canvas) return;
    const list = Array.isArray(buckets) && buckets.length ? buckets : [];
    const entry = registry.get(canvas) || {pointer: null, bound: false};

    const draw = () => {
      const pal = palette();
      const {ctx, w, h} = prepareCanvas(canvas, 220, 32);
      if (!list.length) return;
      const gap = 2;
      const barW = Math.max(3, (w - gap * (list.length - 1)) / list.length);
      const barTop = 3;
      const barH = Math.max(14, h - 6);

      let hoverIdx = -1;
      if (entry.pointer) {
        const idx = Math.floor(entry.pointer.x / (barW + gap));
        if (idx >= 0 && idx < list.length) hoverIdx = idx;
      }

      list.forEach((b, idx) => {
        const x = idx * (barW + gap);
        const st = b.status || "idle";
        ctx.fillStyle = st === "down" ? pal.bad
          : st === "degraded" ? pal.warn
          : st === "ok" ? pal.ok
          : pal.idle;
        ctx.globalAlpha = hoverIdx >= 0 && hoverIdx !== idx ? 0.55 : 0.92;
        drawRoundedRect(ctx, x, barTop, Math.max(2, barW), barH, 2);
        ctx.fill();
      });
      ctx.globalAlpha = 1;

      if (hoverIdx >= 0) {
        const b = list[hoverIdx];
        const statusTxt = b.status === "down" ? L("故障", "Down") : b.status === "degraded" ? L("降级", "Degraded") : b.status === "ok" ? L("正常", "OK") : L("无流量", "Idle");
        const hx = hoverIdx * (barW + gap) + barW / 2;
        const msg = `${b.hour || ""} ${statusTxt} · ${b.requests || 0} ${L("次", "reqs")}${b.errors ? " / " + b.errors + L(" 错误", " err") : ""}`;
        ctx.save();
        ctx.font = "600 10.5px Inter, system-ui, sans-serif";
        const tw = Math.min(w - 8, ctx.measureText(msg).width + 14);
        let bx = hx - tw / 2;
        if (bx < 2) bx = 2;
        if (bx + tw > w - 2) bx = w - tw - 2;
        drawRoundedRect(ctx, bx, 2, tw, h - 4, 5);
        ctx.fillStyle = pal.tipBg;
        ctx.fill();
        ctx.fillStyle = pal.tipInk;
        ctx.textAlign = "center";
        ctx.textBaseline = "middle";
        ctx.fillText(truncateText(ctx, msg, tw - 8), bx + tw / 2, h / 2);
        ctx.restore();
      }
    };

    entry.draw = draw;
    registry.set(canvas, entry);
    activeCanvases.add(canvas);
    if (!entry.bound) {
      bindPointer(canvas);
      entry.bound = true;
    }
    draw();
  }

  function niceCeiling(val) {
    if (val <= 10) return 10;
    const exp = Math.pow(10, Math.floor(Math.log10(val)));
    const frac = val / exp;
    const nice = frac <= 1.2 ? 1.2 : frac <= 1.5 ? 1.5 : frac <= 2 ? 2 : frac <= 3 ? 3 : frac <= 5 ? 5 : frac <= 8 ? 8 : 10;
    return nice * exp;
  }

  function fmtTokAxis(v) {
    if (v >= 1_000_000) return (v / 1_000_000).toFixed(v >= 10_000_000 ? 0 : 1) + "M";
    if (v >= 1_000) return (v / 1_000).toFixed(v >= 10_000 ? 0 : 1) + "K";
    return String(Math.round(v));
  }

  function redrawAll() {
    for (const canvas of Array.from(activeCanvases)) {
      if (!document.body.contains(canvas)) {
        activeCanvases.delete(canvas);
        continue;
      }
      const entry = registry.get(canvas);
      if (entry && entry.draw) entry.draw();
    }
  }

  let resizeTimer = null;
  window.addEventListener("resize", () => {
    clearTimeout(resizeTimer);
    resizeTimer = setTimeout(redrawAll, 100);
  });

  global.YUECharts = {
    renderDonutChart,
    renderDualAxisTrendChart,
    renderUptimeStrip,
    redrawAll,
    palette
  };
})(globalThis);
