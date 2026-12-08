// Check: the flow graph renders correctly for a flow WITH back edges.
//
// This is the layout that used to be broken two ways:
//   1. the level-BFS never converged on `pick_transport → … → back_to_transport
//      → pick_transport`, busy-looping the main thread and freezing the page;
//   2. once it converged it produced truncated labels, overlapping nodes and
//      branch conditions spilling outside the canvas.
import http from 'node:http';
import { bootViewer, jsonRes, makeAsserts, sleep } from './harness.mjs';

const BASE = process.env.VIEWER_BASE || 'http://127.0.0.1:8787';
const FLOW = process.env.VIEWER_FLOW || 'trip-planner';

async function getFlows() {
  return new Promise((resolve, reject) => {
    const req = http.get(new URL('/v1/flows', BASE), (res) => {
      let body = '';
      res.setEncoding('utf8');
      res.on('data', (c) => { body += c; });
      res.on('end', () => {
        try {
          resolve(JSON.parse(body));
        } catch (err) {
          reject(err);
        }
      });
    });
    req.on('error', reject);
    req.end();
  });
}

const flows = await getFlows();

const { document } = bootViewer({
  fetchImpl: async (url) => {
    if (url.endsWith('/health')) return jsonRes({ status: 'ok' });
    if (url.endsWith('/v1/flows')) return jsonRes(flows);
    throw new Error('unexpected ' + url);
  },
});

// The page loads flows asynchronously on start.
await sleep(250);

const assert = makeAsserts();
const svg = document.getElementById('graph');
const boxes = [...svg.querySelectorAll('g.nd')].map((g) => {
  const r = g.querySelector('rect');
  return {
    id: g.id.replace(/^n-/, ''),
    kind: g.dataset.kind,
    x: +r.getAttribute('x'),
    y: +r.getAttribute('y'),
    w: +r.getAttribute('width'),
    h: +r.getAttribute('height'),
    label: g.querySelector('text').textContent,
  };
});
const edges = [...svg.querySelectorAll('path.ed')].map((p) => ({
  from: p.dataset.from,
  to: p.dataset.to,
  back: p.getAttribute('stroke-dasharray') === '4 3',
}));
const edgeLabels = [...svg.querySelectorAll('text.edge-label')];
const [,, vw, vh] = svg.getAttribute('viewBox').split(' ').map(Number);
const flow = flows.flows.find((f) => f.name === FLOW) || flows.flows[0];

console.log(`\ngraph: ${boxes.length} nodes, ${edges.length} edges, ${edgeLabels.length} labels, ${vw}x${vh}\n`);

// --- structure
assert(boxes.length === flow.nodes.length, `every node is drawn (${boxes.length}/${flow.nodes.length})`);
assert(edges.length >= boxes.length - 1, `edges connect the graph (${edges.length})`);

// --- labels are complete, not truncated
const truncated = boxes.filter((b) => b.label.includes('…'));
assert(truncated.length === 0, 'no node label is truncated' + (truncated.length ? ': ' + truncated.map((b) => b.label).join(', ') : ''));

// --- no overlapping nodes
const overlaps = [];
for (let i = 0; i < boxes.length; i++) {
  for (let j = i + 1; j < boxes.length; j++) {
    const a = boxes[i];
    const b = boxes[j];
    if (a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h) overlaps.push(`${a.id}/${b.id}`);
  }
}
assert(overlaps.length === 0, 'no two nodes overlap' + (overlaps.length ? ': ' + overlaps.join(', ') : ''));

// --- everything stays inside the canvas
const outside = boxes.filter((b) => b.x < 0 || b.y < 0 || b.x + b.w > vw || b.y + b.h > vh);
assert(outside.length === 0, 'all nodes fit inside the canvas' + (outside.length ? ': ' + outside.map((b) => b.id).join(', ') : ''));

// --- every edge points at a node that exists
const ids = new Set(boxes.map((b) => b.id));
const dangling = edges.filter((e) => !ids.has(e.from) || !ids.has(e.to));
assert(dangling.length === 0, 'no edge points at a missing node');

// --- back edges are recognised (dashed) rather than folding the loop into rows
const back = edges.filter((e) => e.back);
assert(back.length > 0, `back edges are drawn dashed (${back.length}: ${back.map((e) => e.from + '→' + e.to).join(', ')})`);

// --- the main path descends monotonically by row
const byId = new Map(boxes.map((b) => [b.id, b]));
const mainPath = [];
let cur = flow.entry;
while (cur && byId.has(cur) && mainPath.length <= flow.nodes.length) {
  mainPath.push(byId.get(cur));
  const node = flow.nodes.find((n) => n.id === cur);
  cur = node && node.next;
}
const descending = mainPath.every((n, i) => i === 0 || n.y > mainPath[i - 1].y);
assert(descending, `main path reads top-to-bottom (${mainPath.length} nodes: ${mainPath.map((n) => n.id).join(' → ')})`);

// --- branch conditions are readable, present and inside the canvas
const labelsInBounds = edgeLabels.every((t) => {
  const x = +t.getAttribute('x');
  const y = +t.getAttribute('y');
  return x >= 0 && x <= vw && y >= 0 && y <= vh;
});
assert(labelsInBounds, `branch condition labels stay inside the canvas (${edgeLabels.length})`);

const branchNodes = flow.nodes.filter((n) => (n.edges || []).some((e) => e && e.label));
const expectedLabels = branchNodes.reduce((s, n) => s + n.edges.filter((e) => e && e.label).length, 0);
assert(edgeLabels.length >= expectedLabels, `every branch condition is labelled (${edgeLabels.length} >= ${expectedLabels})`);

// --- arrowheads are defined (the marker is referenced by CSS)
assert(svg.querySelector('marker#arrowhead'), 'arrowhead marker is defined');

assert.summary();
