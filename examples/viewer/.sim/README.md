# viewer checks

Headless checks for `examples/viewer/index.html`.

The viewer is plain DOM code with no framework, so the page script is run inside
[linkedom](https://github.com/WebReflection/linkedom) instead of a browser. That
makes the checks runnable on hosts where Chromium cannot start (no DBus, locked
down sandbox) — which is otherwise the only way to exercise this page.

## Run

```bash
# 1. start the viewer (separate shell)
cd examples/trip-flow && go run . -mock -dry-run -serve

# 2. run the checks
cd examples/viewer/.sim && npm install && npm test
```

## What is covered

| check | pins |
|---|---|
| `check-graph.mjs` | layout of a flow **with back edges**: no truncated labels, no overlapping nodes, everything inside the canvas, back edges drawn dashed, main path reads top-to-bottom, branch conditions labelled |
| `check-interactive.mjs` | the click-to-answer round trip (SSE `choice.requested` → `POST /answer`), the **rebook loop** (`train → change → plane`), and recovery after a mid-stream failure |

## Why these specific cases

Two bugs motivated them, both reachable only from this example:

1. **Frozen page.** The level-BFS used "longest path", so the cycle
   `pick_transport → … → back_to_transport → pick_transport` raised the level on
   every lap and never converged — the main thread spun forever. Flows without
   back edges (every other example) never hit it.

2. **Permanently stuck on 运行中.** The error path called a helper
   (`appendTimeline`) that did not exist. The `ReferenceError` was thrown from
   inside `catch`, so `finally` never ran: `running` stayed `true` and every
   later click was swallowed by `if (running) return`.

## Notes

- The checks talk to a **live** server, so they use the real flow definition and
  a real recorded SSE stream. Changing `config/trip-planner*.yaml` changes what
  is asserted.
- `check-interactive.mjs` gates the SSE stream per choice, reproducing the
  request/response ordering a browser sees. Replaying the stream all at once
  would hide the bug, because the page would never actually answer anything.
- `VIEWER_BASE` (default `http://127.0.0.1:8787`) and `VIEWER_FLOW`
  (default `trip-planner`) override the target.
