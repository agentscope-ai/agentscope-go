import './setup.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { renderMarkdown, tryFormatJSON } from '../static/js/markdown.js';

test('escapes raw HTML (no script/img injection)', () => {
  const out = renderMarkdown('<script>alert(1)</script><img src=x onerror=alert(1)>');
  assert.ok(!out.includes('<script>'));
  assert.ok(!out.includes('<img'));
  assert.ok(out.includes('&lt;script&gt;'));
});

test('only http(s) links become anchors', () => {
  const out = renderMarkdown('[ok](https://a.b) [bad](javascript:alert(1)) [data](data:text/html,x)');
  assert.ok(out.includes('<a href="https://a.b"'));
  assert.ok(!out.includes('<a href="javascript:'));
  assert.ok(!out.includes('<a href="data:'));
});

test('renders headings, lists, code, blockquote, table', () => {
  const out = renderMarkdown('## Title\n\n- a\n- b\n\n> quote\n\n`code`\n\n```js\nlet x=1;\n```\n\n| a | b |\n|---|---|\n| 1 | 2 |');
  assert.ok(out.includes('<h2>Title</h2>'));
  assert.ok(out.includes('<ul><li>a</li><li>b</li></ul>'));
  assert.ok(out.includes('<blockquote>quote</blockquote>'));
  assert.ok(out.includes('<code>code</code>'));
  assert.ok(out.includes('<pre><code class="lang-js">let x=1;</code></pre>'));
  assert.ok(out.includes('<table>'));
});

test('tryFormatJSON pretty-prints valid JSON, passes through otherwise', () => {
  assert.equal(tryFormatJSON('{"a":1}'), '{\n  "a": 1\n}');
  assert.equal(tryFormatJSON('not json'), 'not json');
});

test('fenced code emits code-wrap with lang tag and copy button', () => {
  const out = renderMarkdown('```go\nfmt.Println(1)\n```');
  assert.ok(out.includes('<div class="code-wrap">'));
  assert.ok(out.includes('<span class="code-lang">go</span>'));
  assert.ok(out.includes('<button class="code-copy" type="button">Copy</button>'));
  assert.ok(out.includes('<pre><code class="lang-go">fmt.Println(1)</code></pre>'));
});
