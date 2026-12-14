// Run with node --test pkg/agentscope/webui/session-navigation.test.cjs
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

test('Studio only keeps the visible transcript when reselecting the active session', async () => {
  const messages = { innerHTML: '', dataset: {} };
  const label = {};
  const document = {
    addEventListener() {},
    getElementById(id) {
      if (id === 'chat-messages') return messages;
      if (id === 'chat-session-id') return label;
      return { classList: { add() {}, remove() {} }, focus() {} };
    },
  };
  const studio = { document };
  const script = fs.readFileSync(path.join(__dirname, 'static/app.js'), 'utf8');
  vm.runInNewContext(script, studio);

  await studio.switchSession('alpha');
  messages.innerHTML = 'first reply';
  await studio.switchSession('alpha');
  assert.equal(messages.innerHTML, 'first reply');

  await studio.switchSession('beta');
  assert.equal(messages.innerHTML, '');
  messages.innerHTML = 'second reply';
  await studio.switchSession('alpha');
  assert.equal(label.textContent, 'alpha');
  assert.equal(messages.innerHTML, '');
});
