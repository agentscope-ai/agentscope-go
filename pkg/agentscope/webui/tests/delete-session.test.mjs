import './setup.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { setImmediate as tick } from 'node:timers/promises';
import { installDOM } from './dom-shim.js';

const html = readFileSync(new URL('../static/index.html', import.meta.url), 'utf8');
const id = (name) => document.getElementById(name);
const click = (node) => node.dispatchEvent({ type: 'click', stopPropagation() {} });
const select = (index) => click(document.querySelectorAll('.session-item')[index]);
const remove = (index) => click(document.querySelectorAll('.session-delete')[index]);
const send = (text) => {
  id('chat-input').value = text;
  click(id('btn-send'));
};

// Load the actual app wiring in a fresh document and hold DELETE until the test settles it.
async function studio(t) {
  const doc = installDOM();
  for (const [, tag, name] of html.matchAll(/<(\w+)[^<>]*? id="([^"]+)"/g)) {
    const node = doc.createElement(tag);
    node.setAttribute('id', name);
    doc.body.append(node);
  }
  global.__es.length = 0;
  const requests = [];
  t.mock.method(global, 'setInterval', () => 0);
  t.mock.method(global, 'setTimeout', () => 0);
  t.mock.method(global, 'fetch', async (url, options) => {
    if (url === '/healthz') return { ok: true };
    if (url === '/api/sessions') return { ok: true, json: async () => [{ session_id: 'A' }, { session_id: 'B' }] };
    assert.equal(options.method, 'DELETE');
    return new Promise((resolve, reject) => requests.push({ url, resolve, reject }));
  });
  await import(`../static/app.js?case=${encodeURIComponent(t.name)}`);
  await tick();
  select(0);
  send('hello');
  const [a] = global.__es;
  assert.match(a.url, /session_id=A&/);
  return { a, requests };
}

for (const ok of [true, false]) {
  test(`deleting B from B leaves A streaming (success: ${ok})`, async (t) => {
    const { a, requests } = await studio(t);
    select(1);
    if (ok) click(id('btn-delete-session'));
    else remove(1);
    assert.equal(requests[0].url, '/api/session/B');
    assert.equal(a.closed, false);
    requests[0].resolve(ok ? { ok, status: 204 } : { ok, status: 400, json: async () => ({ error: 'busy' }) });
    await tick();
    assert.equal(id('chat-session-id').textContent, ok ? 'A' : 'B');
    assert.equal(a.closed, false);
    assert.equal(id('btn-send').disabled, true);
    a.emit('text_block_delta', { delta: 'still here' });
    if (!ok) {
      assert.doesNotMatch(id('chat-messages').textContent, /still here/);
      select(0);
    }
    a.emit('reply_end', {});
    assert.match(id('chat-messages').textContent, /still here/);
    assert.equal(id('btn-send').disabled, false);
  });
}

test('deleting A from B stops A only on success and allows a failed request to be retried', async (t) => {
  const { a, requests } = await studio(t);
  select(1);
  remove(0);
  requests[0].reject(new Error('offline'));
  await tick();
  assert.match(id('toast-region').textContent, /offline/);
  assert.equal(a.closed, false);
  remove(0);
  assert.equal(a.closed, false);
  requests[1].resolve({ ok: true, status: 204 });
  await tick();
  assert.equal(a.closed, true);
  assert.equal(id('chat-session-id').textContent, 'B');
  assert.equal(id('btn-send').disabled, false);
});

for (const stop of [true, false]) {
  test(`a delayed delete cannot interrupt a newer reply (manual stop: ${stop})`, async (t) => {
    const { a, requests } = await studio(t);
    remove(0);
    if (stop) {
      select(1);
      click(id('btn-stop'));
      select(0);
    } else a.emit('reply_end', {});
    assert.equal(a.closed, true);
    assert.equal(id('btn-stop').classList.contains('hidden'), true);
    assert.equal(id('btn-send').disabled, true);
    remove(0);
    assert.equal(requests.length, 1);
    send('draft');
    id('chat-input').dispatchEvent({ type: 'keydown', key: 'Enter', preventDefault() {} });
    assert.equal(global.__es.length, 1);
    assert.equal(id('chat-input').value, 'draft');
    select(1);
    assert.equal(id('btn-send').disabled, false);
    send('next');
    const b = global.__es[1];
    assert.match(b.url, /session_id=B&/);
    requests[0].resolve({ ok: true, status: 204 });
    await tick();
    assert.equal(b.closed, false);
    assert.equal(id('btn-send').disabled, true);
    b.emit('reply_end', {});
    assert.equal(id('btn-send').disabled, false);
  });
}

test('a failed delete re-enables sending without losing the draft', async (t) => {
  const { a, requests } = await studio(t);
  a.emit('reply_end', {});
  id('chat-input').value = 'draft';
  click(id('btn-delete-session'));
  assert.equal(id('btn-send').disabled, true);
  requests[0].reject(new Error('offline'));
  await tick();
  assert.equal(id('btn-send').disabled, false);
  assert.equal(id('chat-input').value, 'draft');
  click(id('btn-send'));
  assert.match(global.__es[1].url, /session_id=A&message=draft/);
  global.__es[1].emit('reply_end', {});
});
