import { api } from './api.js';
import { el } from './utils.js';

const svgNS = 'http://www.w3.org/2000/svg';

const NODE_W = 190;
const NODE_H = 54;
const COL_GAP = 250;
const ROW_GAP = 76;
const MIN_SCALE = 0.2;
const MAX_SCALE = 2.2;
const TITLE_MAX = 24;

const EDGE_STYLES = {
  depends_on: { stroke: 'var(--accent)', width: 1.8, dash: '' },
  parent: { stroke: 'var(--text-muted)', width: 1.2, dash: '4 3' },
  reference: { stroke: 'var(--user-color)', width: 1.2, dash: '2 3' },
  makes_stale: { stroke: 'var(--stale-color)', width: 1.4, dash: '6 3' },
};

// Per-project view state survives SSE-driven re-renders and tab switches.
const viewStates = new Map();
function viewStateFor(projectKey) {
  if (!viewStates.has(projectKey)) {
    viewStates.set(projectKey, { pan: { x: 0, y: 0 }, scale: 1, showParentEdges: true, showRefEdges: true, showRuleEdges: true });
  }
  return viewStates.get(projectKey);
}

function svgEl(tag, attrs = {}, style = {}) {
  const node = document.createElementNS(svgNS, tag);
  for (const [k, v] of Object.entries(attrs)) node.setAttribute(k, String(v));
  Object.assign(node.style, style);
  return node;
}

function truncate(s, max) {
  return s.length > max ? s.slice(0, max - 1) + '…' : s;
}

function colorForNode(n) {
  if (n.status === 'cancelled') return { fill: 'var(--bg-subtle)', stroke: 'var(--text-muted)' };
  if (n.needs_update) return { fill: 'var(--stale-soft)', stroke: 'var(--stale-color)' };
  if (n.status === 'done') return { fill: 'var(--done-soft)', stroke: 'var(--done-color)' };
  if (n.owner_role === 'user') return { fill: 'var(--user-soft)', stroke: 'var(--user-color)' };
  if (n.status === 'in_progress') return { fill: 'var(--wip-soft)', stroke: 'var(--wip-color)' };
  if (n.effective_state === 'blocked_by_deps' || n.effective_state === 'blocked_external') {
    return { fill: 'var(--danger-soft)', stroke: 'var(--danger-color)' };
  }
  return { fill: 'var(--bg-elev)', stroke: 'var(--border)' };
}

// Layered layout: longest-path layering over parent + dependency edges, then a few
// barycenter sweeps so nodes sit near their neighbours and edges cross less.
function layout(nodes, edges) {
  const keys = nodes.map((n) => n.key);
  const known = new Set(keys);
  const preds = new Map(keys.map((k) => [k, []]));
  const succs = new Map(keys.map((k) => [k, []]));
  const indeg = new Map(keys.map((k) => [k, 0]));
  for (const e of edges) {
    if (e.type === 'reference' || e.type === 'makes_stale' || !known.has(e.from) || !known.has(e.to)) continue;
    succs.get(e.from).push(e.to);
    preds.get(e.to).push(e.from);
    indeg.set(e.to, indeg.get(e.to) + 1);
  }

  const layer = new Map();
  const q = keys.filter((k) => indeg.get(k) === 0);
  for (const k of q) layer.set(k, 0);
  while (q.length) {
    const u = q.shift();
    for (const v of succs.get(u)) {
      layer.set(v, Math.max(layer.get(v) || 0, layer.get(u) + 1));
      indeg.set(v, indeg.get(v) - 1);
      if (indeg.get(v) === 0) q.push(v);
    }
  }
  for (const k of keys) if (!layer.has(k)) layer.set(k, 0);

  const cols = [];
  for (const k of keys) {
    const l = layer.get(k);
    (cols[l] ||= []).push(k);
  }
  for (let i = 0; i < cols.length; i++) cols[i] ||= [];

  const row = new Map();
  const reindex = (col) => col.forEach((k, i) => row.set(k, i));
  cols.forEach(reindex);

  const sortBy = (col, neighbours) => {
    const bary = new Map(col.map((k) => {
      const ns = neighbours.get(k).filter((n) => row.has(n));
      return [k, ns.length ? ns.reduce((s, n) => s + row.get(n), 0) / ns.length : row.get(k)];
    }));
    col.sort((a, b) => bary.get(a) - bary.get(b) || row.get(a) - row.get(b));
    reindex(col);
  };
  for (let pass = 0; pass < 4; pass++) {
    for (let i = 1; i < cols.length; i++) sortBy(cols[i], preds);
    for (let i = cols.length - 2; i >= 0; i--) sortBy(cols[i], succs);
  }

  // Vertical placement: start packed, then move each node toward the mean height of its
  // linked neighbours so parents sit beside their children. Each column is solved as an
  // isotonic least-squares fit (pool adjacent violators) that keeps order and ROW_GAP
  // spacing; the tallest column stays packed as an anchor so the layout cannot drift.
  const y = new Map();
  cols.forEach((col) => col.forEach((k, i) => y.set(k, i * ROW_GAP)));
  let anchor = 0;
  cols.forEach((col, i) => { if (col.length > cols[anchor].length) anchor = i; });
  const settle = (col) => {
    // Substitute z_i = y_i - i*GAP: spacing constraints become z non-decreasing.
    const blocks = [];
    col.forEach((k, i) => {
      const ns = preds.get(k).concat(succs.get(k));
      const want = ns.length ? ns.reduce((s, n) => s + y.get(n), 0) / ns.length : y.get(k);
      blocks.push({ sum: want - i * ROW_GAP, n: 1 });
      while (blocks.length > 1) {
        const top = blocks[blocks.length - 1];
        const prev = blocks[blocks.length - 2];
        if (prev.sum / prev.n <= top.sum / top.n) break;
        prev.sum += top.sum;
        prev.n += top.n;
        blocks.pop();
      }
    });
    let i = 0;
    for (const blk of blocks) {
      const z = blk.sum / blk.n;
      for (let j = 0; j < blk.n; j++, i++) y.set(col[i], z + i * ROW_GAP);
    }
  };
  for (let pass = 0; pass < 8; pass++) {
    for (let i = 0; i < cols.length; i++) if (i !== anchor) settle(cols[i]);
    for (let i = cols.length - 1; i >= 0; i--) if (i !== anchor) settle(cols[i]);
  }
  let minY = Infinity;
  for (const v of y.values()) minY = Math.min(minY, v);

  const pos = new Map();
  cols.forEach((col, l) => col.forEach((k) => pos.set(k, { x: 40 + l * COL_GAP, y: 40 + y.get(k) - minY })));
  return pos;
}

export async function renderGraphView(container, state, cb) {
  if (!state.activeProjectKey) {
    container.replaceChildren(el('p', { class: 'muted', text: 'Select a project in the sidebar to view its dependency graph.' }));
    return;
  }

  const projectKey = state.activeProjectKey;
  const data = await api.getGraph(projectKey);
  if (!data.nodes || data.nodes.length === 0) {
    container.replaceChildren(el('p', { class: 'muted', text: 'No tasks in this project yet.' }));
    return;
  }

  const vs = viewStateFor(projectKey);
  const externalCount = data.nodes.filter((n) => n.external).length;

  const toolbar = el('div', { class: 'graph-toolbar' }, [
    el('div', { class: 'graph-toolbar-group' }, [
      el('label', { class: 'checkbox-inline' }, [
        el('input', { type: 'checkbox', checked: vs.showParentEdges, onChange: (e) => { vs.showParentEdges = e.target.checked; draw(); } }),
        'Parent/Subtask links',
      ]),
      el('label', { class: 'checkbox-inline' }, [
        el('input', { type: 'checkbox', checked: vs.showRefEdges, onChange: (e) => { vs.showRefEdges = e.target.checked; draw(); } }),
        'References',
      ]),
      el('label', { class: 'checkbox-inline' }, [
        el('input', { type: 'checkbox', checked: vs.showRuleEdges, onChange: (e) => { vs.showRuleEdges = e.target.checked; draw(); } }),
        'Staleness rules',
      ]),
      el('button', {
        type: 'button',
        class: 'btn btn-sm',
        text: 'Reset view',
        onClick: () => { vs.pan = { x: 0, y: 0 }; vs.scale = 1; updateTransform(); },
      }),
      externalCount > 0
        ? el('span', { class: 'badge badge-neutral', text: `${externalCount} cross-project task${externalCount === 1 ? '' : 's'}` })
        : null,
    ]),
    el('span', { class: 'muted graph-hint', text: 'Drag to pan · scroll to zoom · click a node to inspect' }),
  ]);

  const wrap = el('div', { class: 'graph-canvas-wrap' });
  const svg = svgEl('svg', { class: 'graph-svg' });
  wrap.append(svg);
  container.replaceChildren(toolbar, wrap);

  const pos = layout(data.nodes, data.edges);
  const gRoot = svgEl('g');

  function updateTransform() {
    gRoot.setAttribute('transform', `translate(${vs.pan.x}, ${vs.pan.y}) scale(${vs.scale})`);
  }

  // Panning uses pointer capture on the canvas itself, so no window-level listeners are
  // registered and nothing outlives this render when the view is replaced.
  let drag = null;
  wrap.addEventListener('pointerdown', (e) => {
    if (e.button !== 0 || e.target.closest('.graph-node')) return;
    drag = { id: e.pointerId, x: e.clientX, y: e.clientY };
    wrap.setPointerCapture(e.pointerId);
    wrap.classList.add('dragging');
  });
  wrap.addEventListener('pointermove', (e) => {
    if (!drag || e.pointerId !== drag.id) return;
    vs.pan.x += e.clientX - drag.x;
    vs.pan.y += e.clientY - drag.y;
    drag.x = e.clientX;
    drag.y = e.clientY;
    updateTransform();
  });
  const endDrag = (e) => {
    if (!drag || e.pointerId !== drag.id) return;
    drag = null;
    wrap.classList.remove('dragging');
  };
  wrap.addEventListener('pointerup', endDrag);
  wrap.addEventListener('pointercancel', endDrag);
  wrap.addEventListener('wheel', (e) => {
    e.preventDefault();
    const factor = e.deltaY < 0 ? 1.08 : 0.92;
    const next = Math.min(MAX_SCALE, Math.max(MIN_SCALE, vs.scale * factor));
    // Zoom around the cursor so the point under it stays put.
    const r = wrap.getBoundingClientRect();
    const cx = e.clientX - r.left;
    const cy = e.clientY - r.top;
    vs.pan.x = cx - ((cx - vs.pan.x) * next) / vs.scale;
    vs.pan.y = cy - ((cy - vs.pan.y) * next) / vs.scale;
    vs.scale = next;
    updateTransform();
  }, { passive: false });

  function buildMarkers() {
    const defs = svgEl('defs');
    for (const [type, style] of Object.entries(EDGE_STYLES)) {
      const marker = svgEl('marker', {
        id: `graph-arrow-${type}`,
        viewBox: '0 0 10 10',
        refX: 9,
        refY: 5,
        markerWidth: 6,
        markerHeight: 6,
        orient: 'auto-start-reverse',
      });
      marker.append(svgEl('path', { d: 'M 0 1 L 10 5 L 0 9 z' }, { fill: style.stroke }));
      defs.append(marker);
    }
    return defs;
  }

  function drawEdge(e) {
    const p1 = pos.get(e.from);
    const p2 = pos.get(e.to);
    if (!p1 || !p2) return null;
    const style = EDGE_STYLES[e.type] || EDGE_STYLES.reference;
    const x1 = p1.x + NODE_W;
    const y1 = p1.y + NODE_H / 2;
    const x2 = p2.x;
    const y2 = p2.y + NODE_H / 2;
    const dx = Math.max(40, Math.abs(x2 - x1) * 0.45);
    const line = svgEl('path', {
      class: `graph-edge graph-edge-${e.type}`,
      d: `M ${x1} ${y1} C ${x1 + dx} ${y1}, ${x2 - dx} ${y2}, ${x2} ${y2}`,
      fill: 'none',
      'stroke-width': style.width,
      'marker-end': `url(#graph-arrow-${e.type in EDGE_STYLES ? e.type : 'reference'})`,
    }, { stroke: style.stroke });
    if (style.dash) line.setAttribute('stroke-dasharray', style.dash);
    const label = e.type === 'depends_on' ? `${e.to} depends on ${e.from}`
      : e.type === 'makes_stale' ? `${e.to} needs update when ${e.from} is done${e.note ? `: ${e.note}` : ''}`
      : e.type === 'parent' ? `${e.from} is parent of ${e.to}`
      : e.note && e.note.startsWith('discovered_from') ? `${e.from} discovered from ${e.to}${e.note.length > 15 ? ` (${e.note.slice(17)})` : ''}`
      : `${e.from} → ${e.to} (${e.note || 'reference'})`;
    line.append(svgEl('title'));
    line.lastChild.textContent = label;
    return line;
  }

  function drawNode(n) {
    const p = pos.get(n.key);
    const c = colorForNode(n);
    const classes = ['graph-node'];
    if (n.status === 'cancelled') classes.push('is-cancelled');
    if (n.external) classes.push('is-external');
    const g = svgEl('g', { class: classes.join(' '), transform: `translate(${p.x}, ${p.y})`, tabindex: 0, role: 'button' });
    g.addEventListener('click', () => cb.selectTask(n.key));
    g.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); cb.selectTask(n.key); }
    });

    const tip = svgEl('title');
    const owner = n.external ? `${n.project_key} project` : n.owner_role;
    tip.textContent = `${n.key} — ${n.title}\n${n.effective_state || n.status} · ${owner} · ${n.kind}${n.needs_update ? ' · needs update' : ''}`;

    const rect = svgEl('rect', { width: NODE_W, height: NODE_H }, { fill: c.fill, stroke: c.stroke });
    if (n.external) rect.setAttribute('stroke-dasharray', '5 3');

    const meta = n.external ? `${n.key} · other project`
      : `${n.key} · ${n.owner_role}${n.status === 'cancelled' ? ' · cancelled' : ''}${n.needs_update ? ' · STALE' : ''}`;
    const tKey = svgEl('text', { x: 10, y: 18, 'font-size': 11, class: 'graph-node-meta' });
    tKey.textContent = meta;

    const tTitle = svgEl('text', { x: 10, y: 38, 'font-size': 12.5, 'font-weight': 600, class: 'graph-node-title' });
    tTitle.textContent = truncate(n.title, TITLE_MAX);

    g.append(tip, rect, tKey, tTitle);
    return g;
  }

  function draw() {
    svg.replaceChildren(buildMarkers(), gRoot);
    gRoot.replaceChildren();
    updateTransform();
    const edgeLayer = svgEl('g', { class: 'graph-edges' });
    for (const e of data.edges) {
      if (e.type === 'parent' && !vs.showParentEdges) continue;
      if (e.type === 'reference' && !vs.showRefEdges) continue;
      if (e.type === 'makes_stale' && !vs.showRuleEdges) continue;
      const line = drawEdge(e);
      if (line) edgeLayer.append(line);
    }
    const nodeLayer = svgEl('g', { class: 'graph-nodes' });
    for (const n of data.nodes) nodeLayer.append(drawNode(n));
    gRoot.append(edgeLayer, nodeLayer);
  }

  draw();
}
