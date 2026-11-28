import { api } from './api.js';
import { el } from './utils.js';

export async function renderGraphView(container, state, cb) {
  if (!state.activeProjectKey) {
    container.replaceChildren(el('p', { class: 'muted', text: 'Select a project in the sidebar to view its dependency graph.' }));
    return;
  }

  const data = await api.getGraph(state.activeProjectKey);
  if (!data.nodes || data.nodes.length === 0) {
    container.replaceChildren(el('p', { class: 'muted', text: 'No tasks in this project yet.' }));
    return;
  }

  let showParentEdges = true;
  let showRefEdges = true;

  const toolbar = el('div', { class: 'graph-toolbar' }, [
    el('div', { style: 'display:flex;gap:12px;align-items:center;' }, [
      el('label', { class: 'checkbox-inline' }, [
        el('input', { type: 'checkbox', checked: true, onChange: (e) => { showParentEdges = e.target.checked; draw(); } }),
        'Parent/Subtask links',
      ]),
      el('label', { class: 'checkbox-inline' }, [
        el('input', { type: 'checkbox', checked: true, onChange: (e) => { showRefEdges = e.target.checked; draw(); } }),
        'References',
      ]),
    ]),
    el('span', { class: 'muted', text: 'Drag canvas to pan, scroll to zoom, click any node to inspect.' }),
  ]);

  const wrap = el('div', { class: 'graph-canvas-wrap' });
  const svgNS = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(svgNS, 'svg');
  svg.setAttribute('class', 'graph-svg');
  wrap.append(svg);

  container.replaceChildren(toolbar, wrap);

  // Layered topological layout over dependency + parent edges.
  const byKey = new Map(data.nodes.map((n) => [n.key, n]));
  const indeg = new Map(data.nodes.map((n) => [n.key, 0]));
  const adj = new Map(data.nodes.map((n) => [n.key, []]));
  for (const e of data.edges) {
    if (e.type === 'reference') continue;
    if (byKey.has(e.from) && byKey.has(e.to)) {
      adj.get(e.from).push(e.to);
      indeg.set(e.to, (indeg.get(e.to) || 0) + 1);
    }
  }

  const layer = new Map();
  const q = [];
  for (const [k, d] of indeg.entries()) {
    if (d === 0) {
      layer.set(k, 0);
      q.push(k);
    }
  }
  while (q.length) {
    const u = q.shift();
    const lu = layer.get(u) || 0;
    for (const v of adj.get(u) || []) {
      layer.set(v, Math.max(layer.get(v) || 0, lu + 1));
      indeg.set(v, indeg.get(v) - 1);
      if (indeg.get(v) === 0) q.push(v);
    }
  }
  for (const n of data.nodes) {
    if (!layer.has(n.key)) layer.set(n.key, 0);
  }

  const cols = new Map();
  for (const n of data.nodes) {
    const l = layer.get(n.key);
    if (!cols.has(l)) cols.set(l, []);
    cols.get(l).push(n);
  }

  const nodeW = 190;
  const nodeH = 54;
  const colGap = 250;
  const rowGap = 76;
  const pos = new Map();
  for (const [l, nodes] of cols.entries()) {
    nodes.forEach((n, idx) => {
      pos.set(n.key, { x: 40 + l * colGap, y: 40 + idx * rowGap });
    });
  }

  let pan = { x: 0, y: 0 };
  let scale = 1;
  let dragging = false;
  let lastPt = { x: 0, y: 0 };

  wrap.addEventListener('mousedown', (e) => {
    if (e.target.closest('.graph-node')) return;
    dragging = true;
    lastPt = { x: e.clientX, y: e.clientY };
  });
  window.addEventListener('mousemove', (e) => {
    if (!dragging) return;
    pan.x += e.clientX - lastPt.x;
    pan.y += e.clientY - lastPt.y;
    lastPt = { x: e.clientX, y: e.clientY };
    updateTransform();
  });
  window.addEventListener('mouseup', () => { dragging = false; });
  wrap.addEventListener('wheel', (e) => {
    e.preventDefault();
    const factor = e.deltaY < 0 ? 1.08 : 0.92;
    scale = Math.min(2.2, Math.max(0.35, scale * factor));
    updateTransform();
  }, { passive: false });

  const gRoot = document.createElementNS(svgNS, 'g');
  function updateTransform() {
    gRoot.setAttribute('transform', `translate(${pan.x}, ${pan.y}) scale(${scale})`);
  }

  function colorForNode(n) {
    if (n.needs_update) return { fill: 'var(--stale-soft)', stroke: 'var(--stale-color)' };
    if (n.status === 'done') return { fill: 'var(--done-soft)', stroke: 'var(--done-color)' };
    if (n.owner_role === 'user') return { fill: 'var(--user-soft)', stroke: 'var(--user-color)' };
    if (n.status === 'in_progress') return { fill: 'var(--wip-soft)', stroke: 'var(--wip-color)' };
    if (n.effective_state === 'blocked_by_deps' || n.effective_state === 'blocked_external') {
      return { fill: 'var(--danger-soft)', stroke: 'var(--danger-color)' };
    }
    return { fill: 'var(--bg-elev)', stroke: 'var(--border)' };
  }

  function draw() {
    svg.replaceChildren();
    const defs = document.createElementNS(svgNS, 'defs');
    const marker = document.createElementNS(svgNS, 'marker');
    marker.setAttribute('id', 'arrow');
    marker.setAttribute('viewBox', '0 0 10 10');
    marker.setAttribute('refX', '9');
    marker.setAttribute('refY', '5');
    marker.setAttribute('markerWidth', '6');
    marker.setAttribute('markerHeight', '6');
    marker.setAttribute('orient', 'auto-start-reverse');
    const path = document.createElementNS(svgNS, 'path');
    path.setAttribute('d', 'M 0 1 L 10 5 L 0 9 z');
    path.setAttribute('fill', 'currentColor');
    marker.append(path);
    defs.append(marker);
    svg.append(defs);

    gRoot.replaceChildren();
    svg.append(gRoot);
    updateTransform();

    for (const e of data.edges) {
      if (e.type === 'parent' && !showParentEdges) continue;
      if (e.type === 'reference' && !showRefEdges) continue;
      const p1 = pos.get(e.from);
      const p2 = pos.get(e.to);
      if (!p1 || !p2) continue;

      const x1 = p1.x + nodeW;
      const y1 = p1.y + nodeH / 2;
      const x2 = p2.x;
      const y2 = p2.y + nodeH / 2;
      const dx = Math.max(40, Math.abs(x2 - x1) * 0.45);
      const line = document.createElementNS(svgNS, 'path');
      line.setAttribute('d', `M ${x1} ${y1} C ${x1 + dx} ${y1}, ${x2 - dx} ${y2}, ${x2} ${y2}`);
      line.setAttribute('fill', 'none');
      line.setAttribute('marker-end', 'url(#arrow)');
      if (e.type === 'depends_on') {
        line.setAttribute('stroke', 'var(--accent)');
        line.setAttribute('stroke-width', '1.8');
      } else if (e.type === 'parent') {
        line.setAttribute('stroke', 'var(--text-muted)');
        line.setAttribute('stroke-width', '1.2');
        line.setAttribute('stroke-dasharray', '4 3');
      } else {
        line.setAttribute('stroke', 'var(--user-color)');
        line.setAttribute('stroke-width', '1.2');
        line.setAttribute('stroke-dasharray', '2 3');
      }
      gRoot.append(line);
    }

    for (const n of data.nodes) {
      const p = pos.get(n.key);
      const c = colorForNode(n);
      const g = document.createElementNS(svgNS, 'g');
      g.setAttribute('class', 'graph-node');
      g.setAttribute('transform', `translate(${p.x}, ${p.y})`);
      g.addEventListener('click', () => cb.selectTask(n.key));

      const rect = document.createElementNS(svgNS, 'rect');
      rect.setAttribute('width', nodeW);
      rect.setAttribute('height', nodeH);
      rect.setAttribute('fill', c.fill);
      rect.setAttribute('stroke', c.stroke);

      const tKey = document.createElementNS(svgNS, 'text');
      tKey.setAttribute('x', '10');
      tKey.setAttribute('y', '18');
      tKey.setAttribute('font-size', '11');
      tKey.setAttribute('font-family', 'var(--mono)');
      tKey.setAttribute('fill', 'var(--text-muted)');
      tKey.textContent = `${n.key} · ${n.owner_role}${n.needs_update ? ' · STALE' : ''}`;

      const tTitle = document.createElementNS(svgNS, 'text');
      tTitle.setAttribute('x', '10');
      tTitle.setAttribute('y', '38');
      tTitle.setAttribute('font-size', '12.5');
      tTitle.setAttribute('font-weight', '600');
      tTitle.setAttribute('fill', 'var(--text)');
      tTitle.textContent = n.title.length > 23 ? n.title.slice(0, 22) + '…' : n.title;

      g.append(rect, tKey, tTitle);
      gRoot.append(g);
    }
  }

  draw();
}
