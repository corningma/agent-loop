// Runs every headless check against the live viewer.
//
//   cd examples/trip-flow && go run . -mock -dry-run -serve     # in another shell
//   cd examples/viewer/.sim && npm install && npm test
//
// A running server is required: the checks replay real flow definitions and a
// real recorded SSE stream rather than hard-coded fixtures, so a change to the
// pipeline config is picked up automatically.
import { spawn } from 'node:child_process';

const CHECKS = [
  ['check-graph.mjs', 'graph layout for a flow with back edges'],
  ['check-interactive.mjs', 'click-to-answer flow, rebook loop, error recovery'],
];

const serverOk = await new Promise((resolve) => {
  const req = fetch(process.env.VIEWER_BASE || 'http://127.0.0.1:8787/health')
    .then((r) => resolve(r.ok))
    .catch(() => resolve(false));
  return req;
});

if (!serverOk) {
  console.error('viewer is not reachable.');
  console.error('start it first:');
  console.error('  cd examples/trip-flow && go run . -mock -dry-run -serve');
  process.exit(1);
}

let failed = 0;
for (const [file, description] of CHECKS) {
  console.log(`\n── ${description} (${file}) ${'─'.repeat(Math.max(0, 52 - description.length))}`);
  const code = await new Promise((resolve) => {
    const child = spawn(process.execPath, [new URL(file, import.meta.url).pathname], {
      stdio: 'inherit',
    });
    child.on('exit', resolve);
  });
  if (code !== 0) failed++;
}

console.log(`\n${failed === 0 ? '✓ all checks passed' : `✗ ${failed} check(s) failed`}`);
process.exit(failed === 0 ? 0 : 1);
