// Shared helpers for the headless viewer checks.
//
// The page script is run inside linkedom instead of a browser: this host has no
// working Chromium (DBus/sandbox), and the viewer is plain DOM code with no
// framework, so a DOM shim exercises the real code path.
import { createRequire } from 'node:module';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';

const here = path.dirname(fileURLToPath(import.meta.url));
export const repoRoot = path.resolve(here, '../../..');
export const viewerPath = path.join(repoRoot, 'examples/viewer/index.html');

/**
 * Resolve linkedom from the local install.
 *
 * `npm install` in this directory is the supported setup. LINKEDOM_PATH lets a
 * developer point at another checkout (e.g. a shared node_modules) without
 * hard-coding a machine-specific path into the repo.
 */
export function loadLinkedom() {
  const candidates = [path.join(here, 'node_modules/linkedom')];
  if (process.env.LINKEDOM_PATH) candidates.push(process.env.LINKEDOM_PATH);
  for (const c of candidates) {
    try {
      return createRequire(import.meta.url)(c);
    } catch {
      // try the next location
    }
  }
  throw new Error(
    'linkedom not found. Run `npm install` inside examples/viewer/.sim',
  );
}

/** A minimal DOM + fetch environment running the viewer page script. */
export function bootViewer({ fetchImpl, browserGlobals = {} } = {}) {
  const { parseHTML } = loadLinkedom();
  const html = fs.readFileSync(viewerPath, 'utf8');
  const src = html.match(/<script>([\s\S]*?)<\/script>/)[1];
  const bodyHTML = html
    .slice(html.indexOf('<body>'))
    .replace(/<script>[\s\S]*?<\/script>/, '');

  const { document } = parseHTML('<!doctype html>' + bodyHTML);

  const ctx = {
    document,
    location: { search: '', origin: 'http://viewer.test' },
    fetch: fetchImpl,
    // unref so a page timer can never keep a check process alive
    setInterval: (f, ms) => {
      const t = setInterval(f, ms);
      t.unref?.();
      return t;
    },
    clearInterval: (t) => clearInterval(t),
    setTimeout,
    clearTimeout,
    performance,
    URLSearchParams,
    TextDecoder,
    console,
    ...browserGlobals,
  };
  ctx.window = ctx;

  vm.runInNewContext(src, vm.createContext(ctx), { filename: 'viewer.inline.js' });
  return { document, ctx };
}

/** Split a recorded SSE capture into {ev, data} pairs. */
export function parseSSE(text) {
  const frames = [];
  for (const block of text.split('\n\n')) {
    if (!block.trim()) continue;
    let ev = 'message';
    const data = [];
    for (const line of block.split('\n')) {
      if (line.startsWith(':')) continue;
      if (line.startsWith('event:')) ev = line.slice(6).trim();
      else if (line.startsWith('data:')) data.push(line.slice(5).trim());
    }
    if (data.length) frames.push({ ev, data: JSON.parse(data.join('\n')) });
  }
  return frames;
}

/** A JSON response shaped like the viewer's fetch expectations. */
export const jsonRes = (obj) => ({
  ok: true,
  status: 200,
  statusText: 'OK',
  text: async () => JSON.stringify(obj),
});

export const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

/** Assertion helper shared by every check: prints ✓/✗ and sets the exit code. */
export function makeAsserts() {
  const results = [];
  const assert = (cond, message) => {
    results.push({ ok: !!cond, message });
    if (cond) console.log('  ✓', message);
    else {
      console.error('  ✗', message);
      process.exitCode = 1;
    }
    return !!cond;
  };
  assert.summary = () => {
    const failed = results.filter((r) => !r.ok).length;
    console.log(`\n  ${results.length - failed}/${results.length} passed`);
    return failed;
  };
  return assert;
}
