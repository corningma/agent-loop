// Check: the interactive (click-to-answer) path, plus recovery after failures.
//
// Two regressions are pinned here:
//
//  1. Stuck on 运行中 forever. Any error inside the run loop used to call a
//     helper that did not exist; the ReferenceError escaped `catch`, skipped
//     `finally`, and left `running = true` with the button reading 运行中…
//     Every later click was then swallowed by the `if (running) return` guard.
//
//  2. The rebook edge. Choosing "train", going round `confirm_ticket → change →
//     prepare_rebook → pick_transport` and choosing again is the exact sequence
//     a user reported as hanging. The SSE stream is gated per choice here so the
//     round trip matches a real browser instead of being pre-answered.
import http from 'node:http';
import { bootViewer, jsonRes, makeAsserts, parseSSE, sleep } from './harness.mjs';

const BASE = process.env.VIEWER_BASE || 'http://127.0.0.1:8787';
const FLOW = process.env.VIEWER_FLOW || 'trip-planner';

function getJSON(pathname) {
  return new Promise((resolve, reject) => {
    const req = http.get(new URL(pathname, BASE), (res) => {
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

function postSSE(pathname, payload) {
  return new Promise((resolve, reject) => {
    const url = new URL(pathname, BASE);
    const req = http.request(url, {
      method: 'POST',
      headers: { 'content-type': 'application/json', accept: 'text/event-stream' },
    }, (res) => {
      let body = '';
      res.setEncoding('utf8');
      res.on('data', (c) => { body += c; });
      res.on('end', () => resolve(body));
    });
    req.on('error', reject);
    req.end(JSON.stringify(payload));
  });
}

const flows = await getJSON('/v1/flows');

// --- record a rebook run: train → change → plane → confirm → hotel-a
const capture = await postSSE(`/v1/flows/${FLOW}/run`, {
  input: {
    origin: '深圳',
    destination: '北京',
    __choices: 'train,change,plane,confirm,hotel-a',
  },
});
const frames = parseSSE(capture);
if (!frames.length) {
  console.error(`could not capture a run from ${BASE}; is the server up?`);
  process.exit(1);
}

const assert = makeAsserts();

// --- replay it through the page, gating the stream per choice
const CLICKS = ['train', 'change', 'plane', 'confirm', 'hotel-a'];
let waitingForAnswer = false;
let unblock = null;
const posted = [];

const { document } = bootViewer({
  fetchImpl: async (url, opts) => {
    if (url.endsWith('/health')) return jsonRes({ status: 'ok' });
    if (url.endsWith('/v1/flows')) return jsonRes(flows);
    if (url.endsWith('/answer')) {
      posted.push(JSON.parse(opts.body).value);
      if (unblock) { const r = unblock; unblock = null; r(); }
      return jsonRes({ accepted: true });
    }
    if (url.endsWith('/run')) {
      // Deliver frame i, then hold before i+1 when frame i was a
      // choice.requested: that is exactly how the server behaves.
      let i = 0;
      return {
        ok: true, status: 200, statusText: 'OK',
        body: { getReader() { return { async read() {
          if (waitingForAnswer) {
            waitingForAnswer = false;
            await new Promise((r) => { unblock = r; });
          }
          if (i >= frames.length) return { done: true };
          const f = frames[i++];
          if (f.ev === 'choice.requested') waitingForAnswer = true;
          return {
            done: false,
            value: new TextEncoder().encode(
              'event: ' + f.ev + '\ndata: ' + JSON.stringify(f.data) + '\n\n'),
          };
        } }; } },
      };
    }
    throw new Error('unexpected ' + url);
  },
});

const $ = (id) => document.getElementById(id);
const all = (sel) => [...document.querySelectorAll(sel)];

await sleep(250);
assert($('runBtn').disabled === false, 'page loaded with the flow selected');

$('runBtn').onclick();

// Click the scripted answers as they appear, the way a human would.
let clicked = 0;
const deadline = Date.now() + 20000;
while (Date.now() < deadline) {
  await sleep(15);
  const btns = all('#choiceBox .choice button.opt:not([disabled])');
  if (btns.length) {
    const want = CLICKS[clicked];
    const btn = btns.find((b) =>
      b.querySelector('.vl')?.textContent === want
      || b.querySelector('.lb')?.textContent === want);
    if (!btn) break;
    btn.onclick();
    clicked++;
    continue;
  }
  if (/完成|失败/.test($('statePill').textContent)) break;
}

assert(clicked === CLICKS.length, `every choice was clickable (${clicked}/${CLICKS.length})`);
assert(posted.length === CLICKS.length, `one answer POST per click (${posted.length})`);
assert(posted.join(',') === CLICKS.join(','), `answers submitted in order: ${posted.join(',')}`);
assert(/完成/.test($('statePill').textContent), `run finished: "${$('statePill').textContent.trim()}"`);
assert(all('#timeline .tl-item.live').length === 0, 'no row is left in the running state');
assert($('runBtn').disabled === false && $('runBtn').textContent === '运行',
  'run button is usable again after the run');

// The rebook path must show the revisited nodes, otherwise the loop is invisible.
const revisited = all('#graph [id^="vis-"]').filter((v) => /^×[2-9]/.test(v.textContent));
assert(revisited.length > 0, `rebook loop is visible on the graph (${revisited.length} nodes marked ×2+)`);

// --- error recovery: a mid-stream failure must not leave the page stuck
{
  const { document: doc2 } = bootViewer({
    fetchImpl: async (url) => {
      if (url.endsWith('/health')) return jsonRes({ status: 'ok' });
      if (url.endsWith('/v1/flows')) return jsonRes(flows);
      if (url.endsWith('/run')) {
        let n = 0;
        return {
          ok: true, status: 200, statusText: 'OK',
          body: { getReader() { return { async read() {
            if (n++ === 0) {
              return {
                done: false,
                value: new TextEncoder().encode('event: run.start\ndata: {"runId":"r1"}\n\n'),
              };
            }
            throw new Error('connection reset by peer');
          } }; } },
        };
      }
      throw new Error('unexpected ' + url);
    },
  });
  const g = (id) => doc2.getElementById(id);
  await sleep(250);
  g('runBtn').onclick();
  await sleep(600);

  assert(g('runBtn').disabled === false, 'run button is re-enabled after a stream failure');
  assert(g('runBtn').textContent === '运行', 'run button label is restored after a stream failure');
  assert(/失败/.test(g('statePill').textContent), `failure is reported: "${g('statePill').textContent.trim()}"`);
  assert(g('timeline').textContent.includes('connection reset'), 'the failure reason reaches the timeline');
}

assert.summary();
