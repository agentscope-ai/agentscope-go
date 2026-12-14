import './setup.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { MessageView } from '../static/js/messages.js';
import { openStream } from '../static/js/stream.js';

test('SSE events drive the view and reply_end closes the source', () => {
  global.__es.length = 0;
  const view = new MessageView({ role: 'assistant', name: 'A' });
  let ended = 0;
  const controller = openStream({ sessionId: 's', message: 'hi', view, onConfirm: () => {}, onEnd: () => ended++ });
  const es = global.__es[0];
  es.emit('thinking_block_start', { block_id: 't' });
  es.emit('thinking_block_delta', { block_id: 't', delta: 'think' });
  es.emit('thinking_block_end', { block_id: 't' });
  es.emit('tool_call_start', { tool_call_id: 'c', tool_call_name: 'get_weather' });
  es.emit('tool_call_delta', { tool_call_id: 'c', delta: '{}' });
  es.emit('tool_result_start', { tool_call_id: 'c', tool_call_name: 'get_weather' });
  es.emit('tool_result_text_delta', { tool_call_id: 'c', delta: '{"ok":true}' });
  es.emit('tool_result_end', { tool_call_id: 'c', state: 'success' });
  es.emit('text_block_delta', { delta: 'hello' });
  es.emit('reply_end', {});
  assert.ok(view.root.querySelector('.thinking-content').textContent.includes('think'));
  assert.ok(view.root.querySelector('.tool-call-status').textContent === 'done');
  assert.ok(view.root.querySelector('.text-stream').textContent.includes('hello'));
  assert.equal(es.closed, true);
  assert.equal(ended, 1);
  controller.stop(); // idempotent after end
  assert.equal(ended, 1);
});

test('stop closes source and marks empty view stopped', () => {
  global.__es.length = 0;
  const view = new MessageView({ role: 'assistant', name: 'A' });
  let ended = 0;
  const controller = openStream({ sessionId: 's', message: 'hi', view, onConfirm: () => {}, onEnd: () => ended++ });
  controller.stop();
  assert.equal(global.__es[0].closed, true);
  assert.ok(view.root.textContent.includes('(Stopped)'));
  assert.equal(ended, 1);
});
