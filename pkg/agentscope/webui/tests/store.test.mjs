import './setup.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { createStore } from '../static/js/store.js';

test('store set merges and notifies subscribers', () => {
  const store = createStore({ a: 1, b: 2 });
  const seen = [];
  const unsub = store.subscribe((s) => seen.push(s));
  store.set({ b: 3 });
  assert.deepEqual(store.get(), { a: 1, b: 3 });
  assert.equal(seen.length, 1);
  unsub();
  store.set({ a: 9 });
  assert.equal(seen.length, 1);
});
