// Presentational layer: sidebar, header, composer state, confirm bar, dialogs,
// toasts. Rendering reads from the store; handlers are injected by app.js.

import { el, escapeHtml, icon } from './dom.js';
import { api } from './api.js';

export function initChrome() {
  document.getElementById('btn-new-session').innerHTML = `${icon('plus', 15)} New Session`;
  document.getElementById('btn-welcome-create').innerHTML = `${icon('spark', 15)} Create Session`;
  document.getElementById('btn-models').innerHTML = `${icon('cpu', 14)} Models`;
  document.getElementById('btn-send').innerHTML = icon('send', 17);
  document.getElementById('btn-stop').innerHTML = `${icon('stop', 13)} Stop`;
  document.getElementById('btn-delete-session').innerHTML = icon('trash', 15);
  document.getElementById('btn-sidebar-toggle').innerHTML = icon('layers', 15);
  const features = [
    ['layers', 'Streaming reasoning'],
    ['tool', 'Live tool calls'],
    ['shield', 'Human-in-the-loop'],
  ];
  document.getElementById('feature-row').replaceChildren(...features.map(([name, label]) =>
    el('span', { class: 'feature-chip', html: `${icon(name, 14)}<span>${label}</span>` })));
  const previewIcons = { think: 'spark', tool: 'tool', answer: 'send' };
  document.querySelectorAll('.preview-step .step-icon').forEach((node) => {
    const kind = [...node.classList].find((c) => previewIcons[c]);
    if (kind) node.innerHTML = icon(previewIcons[kind], 12);
  });
}

export function renderSessionList(state, { onSelect, onDelete }) {
  const list = document.getElementById('session-list');
  if (!state.sessions.length) {
    list.replaceChildren(el('div', { class: 'empty-state', text: 'No sessions yet — create one to begin.' }));
    return;
  }
  const sorted = [...state.sessions].sort((a, b) => (b.created_at || '').localeCompare(a.created_at || ''));
  list.replaceChildren(...sorted.map((session) => {
    const row = el('div', { class: 'session-row', role: 'listitem' });
    const select = el('button', {
      class: `session-item${session.session_id === state.activeSession ? ' active' : ''}`,
      type: 'button',
      'aria-current': session.session_id === state.activeSession ? 'true' : undefined,
      onclick: () => onSelect(session.session_id),
    },
      el('span', { class: 'session-name', text: session.agent_name || 'assistant' }),
      el('span', { class: 'session-meta', text: session.session_id }),
    );
    const del = el('button', {
      class: 'session-delete', type: 'button', 'aria-label': `Delete session ${session.agent_name}`,
      html: icon('trash', 13),
      onclick: (e) => { e.stopPropagation(); onDelete(session.session_id); },
    });
    row.append(select, del);
    return row;
  }));
}

export function renderHeader(state) {
  const session = state.sessions.find((s) => s.session_id === state.activeSession);
  document.getElementById('chat-session-name').textContent = session?.agent_name || 'Agent';
  document.getElementById('chat-session-id').textContent = state.activeSession || '';
}

export function setStreaming(streaming, deleting = false) {
  document.getElementById('btn-stop').classList.toggle('hidden', !streaming);
  document.getElementById('btn-send').disabled = streaming || deleting;
}

export function setConnection(ok) {
  const dot = document.getElementById('connection-status');
  dot.className = `status-dot ${ok ? 'status-ok' : 'status-bad'}`;
  dot.setAttribute('aria-label', ok ? 'Connected to service' : 'Service unreachable');
  document.getElementById('connection-text').textContent = ok ? 'agentscope-go · connected' : 'agentscope-go · offline';
}

export function announce(text) {
  document.getElementById('sr-status').textContent = text;
}

export function showToast(message, kind = 'error') {
  const region = document.getElementById('toast-region');
  const toast = el('div', { class: `toast ${kind}`, text: message });
  region.append(toast);
  setTimeout(() => toast.remove(), 4200);
}

export function showChat() {
  document.getElementById('welcome-screen').classList.add('hidden');
  document.getElementById('chat-view').classList.remove('hidden');
}
export function showWelcome() {
  document.getElementById('chat-view').classList.add('hidden');
  document.getElementById('welcome-screen').classList.remove('hidden');
}

export function showConfirmBar(data, sessionId, { onApprove, onReject }) {
  const bar = document.getElementById('confirm-bar');
  const tools = (data.tool_calls || []).map((tc) => ({ id: tc.id || tc.tool_call_id, name: tc.name || tc.tool_call_name || 'tool' }));
  const approve = el('button', { class: 'btn btn-primary btn-sm', type: 'button', onclick: () => onApprove(tools) }, 'Approve All');
  bar.replaceChildren(el('div', { class: 'confirm-content' },
    el('div', { class: 'confirm-label', html: `${icon('shield', 15)}<span>Agent requests permission to run tool calls</span>` }),
    el('div', { class: 'confirm-tools' }, ...tools.map((t) => el('span', { class: 'confirm-tool', text: t.name }))),
    el('div', { class: 'confirm-actions' },
      approve,
      el('button', { class: 'btn btn-danger btn-sm', type: 'button', onclick: () => onReject(tools) }, 'Reject All'),
    ),
  ));
  bar.classList.remove('hidden');
  bar.setAttribute('role', 'alertdialog');
  bar.setAttribute('aria-label', 'Tool confirmation required');
  approve.focus();
  announce('Agent requests permission to run tool calls. Approve or reject.');
  return { session_id: sessionId, tool_calls: tools };
}
export function hideConfirmBar() {
  const bar = document.getElementById('confirm-bar');
  bar.classList.add('hidden');
  bar.removeAttribute('role');
  bar.replaceChildren();
}

let overlay = null;
let restoreFocusTo = null;
export function closeDialog() {
  if (!overlay) return;
  overlay.remove();
  overlay = null;
  if (restoreFocusTo && document.contains(restoreFocusTo)) restoreFocusTo.focus();
  restoreFocusTo = null;
}
function trapFocus(dialog, e) {
  if (e.key !== 'Tab') return;
  const focusables = [...dialog.querySelectorAll('button, input, textarea, [tabindex]:not([tabindex="-1"])')].filter((n) => !n.disabled);
  if (!focusables.length) return;
  const first = focusables[0], last = focusables[focusables.length - 1];
  if (e.shiftKey && document.activeElement === first) { e.preventDefault(); last.focus(); }
  else if (!e.shiftKey && document.activeElement === last) { e.preventDefault(); first.focus(); }
}
function openDialog(build, labelledBy) {
  closeDialog();
  restoreFocusTo = document.activeElement;
  overlay = el('div', { class: 'dialog-overlay', onclick: (e) => { if (e.target === overlay) closeDialog(); } });
  const dialog = el('div', { class: 'dialog', role: 'dialog', 'aria-modal': 'true', 'aria-labelledby': labelledBy });
  dialog.addEventListener('keydown', (e) => trapFocus(dialog, e));
  build(dialog);
  overlay.append(dialog);
  document.body.append(overlay);
  const focusable = dialog.querySelector('input, textarea, button');
  if (focusable) focusable.focus();
  return dialog;
}

export function openNewSessionDialog({ onCreate }) {
  openDialog((dialog) => {
    const name = el('input', { id: 'dlg-name', type: 'text', value: 'assistant', maxlength: '64' });
    const prompt = el('textarea', { id: 'dlg-prompt', rows: '3' }, 'You are a helpful assistant.');
    dialog.append(
      el('h3', { id: 'dlg-title', text: 'New session' }),
      el('p', { class: 'dialog-sub', text: 'Spin up an agent with a name and system prompt.' }),
      el('div', { class: 'field' }, el('label', { for: 'dlg-name', text: 'Agent name' }), name),
      el('div', { class: 'field' }, el('label', { for: 'dlg-prompt', text: 'System prompt' }), prompt),
      el('div', { class: 'dialog-actions' },
        el('button', { class: 'btn btn-ghost', type: 'button', onclick: closeDialog }, 'Cancel'),
        el('button', {
          class: 'btn btn-primary', type: 'button',
          onclick: async () => {
            const payload = { agent_name: name.value.trim() || 'assistant', system_prompt: prompt.value.trim() || 'You are a helpful assistant.' };
            closeDialog();
            await onCreate(payload);
          },
        }, 'Create'),
      ),
    );
  }, 'dlg-title');
}

export function openModelsDialog() {
  openDialog(async (dialog) => {
    const content = el('div', {}, el('div', { class: 'loading' }, el('span', { class: 'spinner' }), 'Loading models…'));
    dialog.append(el('h3', { id: 'dlg-models-title', text: 'Models' }), el('p', { class: 'dialog-sub', text: 'Providers available to this service.' }), content);
    try {
      const models = await api.get('/api/models');
      if (!models || !models.length) { content.replaceChildren(el('div', { class: 'empty-state', text: 'No models available' })); return; }
      content.replaceChildren(...models.map((m) => el('div', { class: 'model-card' },
        el('div', { class: 'model-name', text: m.model || m.name || m.id || 'Unknown' }),
        el('div', { class: 'model-meta', text: [m.provider, m.context_length ? `${Number(m.context_length).toLocaleString()} ctx` : ''].filter(Boolean).join(' · ') }),
      )));
    } catch (err) {
      content.replaceChildren(el('div', { class: 'empty-state', text: `Failed to load models: ${escapeHtml(err.message)}` }));
    }
  }, 'dlg-models-title');
}
