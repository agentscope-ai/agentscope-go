// AgentScope Studio — application entry (ES module, no build step).
// Orchestrates the reactive store, per-session message containers and the SSE
// stream controller. Presentational code lives in js/ui.js; each MessageView
// owns its DOM so streams and session switches stay isolated.

import { createStore } from './js/store.js';
import { api } from './js/api.js';
import { el } from './js/dom.js';
import { MessageView } from './js/messages.js';
import { openStream } from './js/stream.js';
import * as ui from './js/ui.js';

const store = createStore({
  sessions: [],
  activeSession: null,
  streaming: false,
  pendingConfirm: null,
});

const sessionViews = new Map(); // session_id -> { container, views }
const pendingDeletes = new Set();
let controller = null;
let prevListKey = '';

const messagesEl = document.getElementById('chat-messages');
const inputEl = document.getElementById('chat-input');

function sessionView(id) {
  if (!sessionViews.has(id)) {
    sessionViews.set(id, { container: el('div', { class: 'chat-inner' }), views: [] });
  }
  return sessionViews.get(id);
}

function nearBottom() {
  return messagesEl.scrollHeight - messagesEl.scrollTop - messagesEl.clientHeight < 90;
}
function scrollBottom(force = false) {
  if (!force && !nearBottom()) return;
  requestAnimationFrame(() => { messagesEl.scrollTop = messagesEl.scrollHeight; });
}

function mountActive() {
  const id = store.get().activeSession;
  messagesEl.replaceChildren();
  if (!id) { ui.showWelcome(); return; }
  ui.showChat();
  messagesEl.append(sessionView(id).container);
  ui.renderHeader(store.get());
  scrollBottom(true);
}

async function loadSessions() {
  try {
    const sessions = await api.get('/api/sessions');
    store.set({ sessions: sessions || [] });
  } catch { /* connection dot reflects reachability */ }
}

function switchSession(id) {
  if (store.get().activeSession === id) { mountActive(); return; }
  store.set({ activeSession: id, pendingConfirm: null });
  ui.hideConfirmBar();
  mountActive();
  inputEl.focus();
}

async function createSession(payload) {
  try {
    const created = await api.post('/api/session', payload);
    await loadSessions();
    const id = created?.session_id || store.get().sessions[0]?.session_id;
    if (id) switchSession(id);
  } catch (err) {
    ui.showToast(`Could not create session: ${err.message}`);
    await loadSessions();
  }
}

function updateComposer() {
  const { activeSession, streaming } = store.get();
  ui.setStreaming(streaming, pendingDeletes.has(activeSession));
}

async function deleteSession(id) {
  if (pendingDeletes.has(id)) return;
  // The user may switch sessions or start a different reply while DELETE is pending.
  const reply = controller?.sessionId === id ? controller : null;
  pendingDeletes.add(id);
  updateComposer();
  try {
    await api.del(`/api/session/${encodeURIComponent(id)}`);
  } catch (err) {
    ui.showToast(`Could not delete session: ${err.message}`);
    return;
  } finally {
    pendingDeletes.delete(id);
    updateComposer();
  }
  if (reply && controller === reply) reply.stop();
  sessionViews.delete(id);
  const remaining = store.get().sessions.filter((s) => s.session_id !== id);
  store.set({ sessions: remaining });
  if (store.get().activeSession === id) {
    store.set({ activeSession: null, pendingConfirm: null });
    ui.hideConfirmBar();
    if (remaining.length) switchSession(remaining[0].session_id);
    else mountActive();
  }
}

function sendMessage() {
  const { activeSession, streaming } = store.get();
  const text = inputEl.value.trim();
  if (!activeSession || streaming || pendingDeletes.has(activeSession) || !text) return;
  inputEl.value = '';
  autoResize();

  const view = sessionView(activeSession);
  const user = new MessageView({ role: 'user', name: 'You', onChange: () => scrollBottom() });
  user.appendText(text);
  user.endText();
  const assistant = new MessageView({ role: 'assistant', name: 'Assistant', onChange: () => scrollBottom() });
  view.container.append(user.root, assistant.root);
  view.views.push(user, assistant);
  scrollBottom(true);

  store.set({ streaming: true });
  controller = openStream({
    sessionId: activeSession,
    message: text,
    view: assistant,
    onConfirm: (data) => {
      const pending = ui.showConfirmBar(data, activeSession, {
        onApprove: (tools) => confirmTools(pending, tools, true),
        onReject: (tools) => confirmTools(pending, tools, false),
      });
      store.set({ pendingConfirm: pending });
    },
    onEnd: () => {
      controller = null;
      store.set({ streaming: false, pendingConfirm: null });
      ui.hideConfirmBar();
      ui.announce('Reply complete.');
      scrollBottom();
    },
  });
}

async function confirmTools(pending, tools, approved) {
  if (!pending) return;
  try {
    await api.post('/api/confirm', {
      session_id: pending.session_id,
      tool_calls: tools.map((t) => ({ id: t.id, confirmed: approved })),
    });
  } catch (err) {
    ui.showToast(`Confirmation failed: ${err.message}`);
  }
  store.set({ pendingConfirm: null });
  ui.hideConfirmBar();
}

function stopStream() { if (controller) controller.stop(); }

function autoResize() {
  inputEl.style.height = 'auto';
  inputEl.style.height = `${Math.min(inputEl.scrollHeight, 180)}px`;
}

async function pollHealth() {
  if (document.hidden) return;
  ui.setConnection(await api.health());
}

function wire() {
  ui.initChrome();
  document.getElementById('btn-new-session').addEventListener('click', () => ui.openNewSessionDialog({ onCreate: createSession }));
  document.getElementById('btn-welcome-create').addEventListener('click', () => ui.openNewSessionDialog({ onCreate: createSession }));
  document.getElementById('btn-models').addEventListener('click', () => ui.openModelsDialog());
  document.getElementById('btn-send').addEventListener('click', sendMessage);
  document.getElementById('btn-stop').addEventListener('click', stopStream);
  document.getElementById('btn-sidebar-toggle').addEventListener('click', () => document.getElementById('sidebar').classList.toggle('collapsed'));
  document.getElementById('btn-delete-session').addEventListener('click', () => {
    const id = store.get().activeSession;
    if (id) deleteSession(id);
  });
  inputEl.addEventListener('input', autoResize);
  inputEl.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); sendMessage(); }
  });
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') ui.closeDialog();
  });

  store.subscribe((state) => {
    const listKey = `${state.activeSession}|${state.sessions.map((s) => s.session_id).join(',')}`;
    if (listKey !== prevListKey) {
      prevListKey = listKey;
      ui.renderSessionList(state, { onSelect: switchSession, onDelete: deleteSession });
    }
    updateComposer();
    if (state.activeSession) ui.renderHeader(state);
  });
}

wire();
mountActive();
loadSessions();
pollHealth();
setInterval(pollHealth, 15000);
