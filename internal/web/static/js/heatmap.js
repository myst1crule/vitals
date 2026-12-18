// Heatmap drawing for VChart: time on x, one row per dimension (bucket) on y,
// the value as a sequential blue ramp (validated palette steps 100-700).
// Light mode runs light->dark with the value; dark mode dark->light, so the
// end that means "near zero" always recedes into the surface.

const RAMP = ['#cce3fd', '#b6d5f8', '#9dc8f7', '#84b9f3', '#6aabf1', '#519ced', '#338ced',
  '#257de0', '#2370cd', '#1b64be', '#1757ac', '#0f4a96', '#0e3d7e'];
const LEVELS = 64;

function rgb(hex) {
  const n = parseInt(hex.slice(1), 16);
  return [n >> 16, (n >> 8) & 255, n & 255];
}

// heatColors returns LEVELS colors from "a little" to "the most".
export function heatColors(dark) {
  const stops = (dark ? [...RAMP].reverse() : RAMP).map(rgb);
  // the first step stays clear of the surface: skip the palest (light) or darkest (dark) step
  const from = 1, span = stops.length - 1 - from;
  const out = [];
  for (let k = 0; k < LEVELS; k++) {
    const p = from + (k / (LEVELS - 1)) * span;
    const i = Math.min(stops.length - 2, Math.floor(p)), f = p - i;
    const a = stops[i], b = stops[i + 1];
    out.push(`rgb(${Math.round(a[0] + (b[0] - a[0]) * f)},${Math.round(a[1] + (b[1] - a[1]) * f)},${Math.round(a[2] + (b[2] - a[2]) * f)})`);
  }
  return out;
}

// Colors follow the square root of the value: a long tail of small counts
// next to one busy bucket stays visible.
export function heatLevel(v, max) {
  if (v == null || !(v > 0) || !(max > 0)) return -1;
  return Math.min(LEVELS - 1, Math.round(Math.sqrt(v / max) * (LEVELS - 1)));
}

export function heatMax(resp) {
  let max = 0;
  for (const se of resp.series) for (const v of se.values) if (v != null && v > max) max = v;
  return max;
}

// drawHeat paints the cells into uPlot's canvas, inside the plot area.
export function drawHeat(u, resp, colors, max) {
  const ctx = u.ctx, pr = uPlot.pxRatio;
  const { left, top, width, height } = u.bbox;
  const rows = resp.series.length, step = resp.step || 1;
  const rowH = height / rows;
  const rowGap = rowH >= 5 * pr ? pr : 0;
  ctx.save();
  ctx.beginPath();
  ctx.rect(left, top, width, height);
  ctx.clip();
  for (let i = 0; i < resp.times.length; i++) {
    // whole pixels, so neighbouring columns meet without antialiased seams
    let x0 = Math.round(u.valToPos(resp.times[i] - step, 'x', true)), x1 = Math.round(u.valToPos(resp.times[i], 'x', true));
    if (x1 < left || x0 > left + width) continue;
    if (x1 - x0 >= 6 * pr) x1 -= pr; // a hairline between wide columns
    const w = Math.max(1, x1 - x0);
    for (let j = 0; j < rows; j++) {
      const lv = heatLevel(resp.series[j].values[i], max);
      if (lv < 0) continue;
      const yb = Math.round(top + height - j * rowH), yt = Math.round(top + height - (j + 1) * rowH) + rowGap;
      ctx.fillStyle = colors[lv];
      ctx.fillRect(x0, yt, w, yb - yt);
    }
  }
  ctx.restore();
}

// rowLabels picks which rows get a label on the y axis so labels never overlap.
export function rowLabels(u, rows) {
  const rowPx = u.bbox.height / uPlot.pxRatio / rows;
  const every = Math.max(1, Math.ceil(14 / Math.max(1, rowPx)));
  const out = [];
  for (let j = 0; j < rows; j += every) out.push(j + 0.5);
  return out;
}
