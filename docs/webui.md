# AgentScope Studio (web UI)

The embedded Studio is a single-page console for observing and steering agents:
session management, streaming reasoning, live tool calls with human-in-the-loop
confirmation, and a model browser. It is served by `pkg/agentscope/webui` from
`//go:embed static` — **no build step and no runtime frontend dependencies**.

## Demo

| Welcome | Conversation |
|---|---|
| ![Studio welcome](images/webui-welcome.png) | ![Studio conversation](images/webui-chat.png) |

Tool calls and results render as collapsible cards with live status:

![Tool calls and results](images/webui-tools.png)

## Architecture

The frontend is native ES modules (no bundler):

- `static/app.js` — entry; reactive store, per-session message containers, SSE
  stream controller.
- `static/js/store.js` — minimal reactive store.
- `static/js/messages.js` — `MessageView`; each message owns its DOM nodes, so
  concurrent streams and session switches never cross wires.
- `static/js/stream.js` — SSE client translating service events into view calls.
- `static/js/markdown.js` — escape-first, dependency-free Markdown rendering.
- `static/js/ui.js` — sidebar, header, dialogs, confirm bar, toasts.
- `static/js/api.js`, `static/js/dom.js` — REST and DOM helpers.

## Design

A spectral brand system (AgentScope cyan `#01C5FF` → blue `#019DFB` → indigo
`#395EEF` → violet `#4701EF`) on a layered dark canvas, with embedded Inter and
Space Grotesk fonts. Accessibility: semantic roles, dialog focus trap/restore,
`role=log` transcript plus a separate polite status, AA contrast, skip link,
keyboard support and `prefers-reduced-motion`.

## Testing

Frontend unit tests run on Node with a small **dependency-free** DOM shim
(`tests/dom-shim.js`, dev-only, never embedded) — no `npm install` is required:

```bash
cd pkg/agentscope/webui
npm test   # node --test tests/*.test.mjs
```

CI runs these in the `webui-frontend` job (Node 22, no install step). Go handler
tests remain in `webui_test.go`.
