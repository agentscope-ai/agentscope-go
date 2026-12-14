import './setup.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { MessageView } from '../static/js/messages.js';

test('two MessageViews own isolated DOM (no cross-stream coupling)', () => {
  const a = new MessageView({ role: 'assistant', name: 'A' });
  const b = new MessageView({ role: 'assistant', name: 'B' });
  a.thinkingStart('t1'); a.thinkingDelta('t1', 'alpha');
  b.toolStart('x1', 'toolB'); b.toolDelta('x1', '{"k":1}');
  assert.ok(a.root.querySelector('.thinking-content').textContent.includes('alpha'));
  assert.equal(a.root.querySelector('.tool-call'), null);
  assert.ok(b.root.querySelector('.tool-call-name').textContent === 'toolB');
  assert.equal(b.root.querySelector('.thinking-block'), null);
});

test('same tool id in two views stays separate', () => {
  const a = new MessageView({ role: 'assistant', name: 'A' });
  const b = new MessageView({ role: 'assistant', name: 'B' });
  a.toolStart('dup', 'ta'); a.toolDelta('dup', 'AAA');
  b.toolStart('dup', 'tb'); b.toolDelta('dup', 'BBB');
  assert.ok(a.root.querySelector('.tool-call-args').textContent.includes('AAA'));
  assert.ok(b.root.querySelector('.tool-call-args').textContent.includes('BBB'));
});

test('stop on empty view shows (Stopped); finish on empty shows (No response)', () => {
  const a = new MessageView({ role: 'assistant', name: 'A' });
  a.stop();
  assert.ok(a.root.textContent.includes('(Stopped)'));
  const b = new MessageView({ role: 'assistant', name: 'B' });
  b.finish();
  assert.ok(b.root.textContent.includes('(No response)'));
});

test('text accumulates and renders markdown; endText removes cursor', () => {
  const v = new MessageView({ role: 'assistant', name: 'A' });
  v.appendText('**bold**');
  // During streaming the node holds plain text (selection/scroll preserved).
  assert.ok(v.root.querySelector('.text-stream').textContent.includes('**bold**'));
  assert.ok(v.root.querySelector('.streaming-cursor'));
  v.endText();
  assert.ok(v.root.querySelector('.text-stream').innerHTML.includes('<strong>bold</strong>'));
  assert.equal(v.root.querySelector('.streaming-cursor'), null);
});
