// MessageView owns every DOM node for one message. Stream events mutate the
// view through methods; nothing queries the document by global ID, so two
// concurrent streams or a session switch can never cross wires.
// Streaming appends plain text incrementally (preserving selection and scroll
// anchoring); Markdown is rendered once when the text block ends.

import { el, escapeHtml, icon, fmtTime } from './dom.js';
import { renderMarkdown, tryFormatJSON } from './markdown.js';

function collapsible(root, header) {
  const sync = () => header.setAttribute('aria-expanded', String(!root.classList.contains('collapsed')));
  const toggle = () => { root.classList.toggle('collapsed'); sync(); };
  header.addEventListener('click', toggle);
  header.setAttribute('role', 'button');
  header.setAttribute('tabindex', '0');
  header.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); toggle(); }
  });
  sync();
}

export class MessageView {
  constructor({ role, name, time = fmtTime(), onChange = () => {} }) {
    this.role = role;
    this.onChange = onChange;
    this.textContent = '';
    this.textNode = null;
    this.thinking = new Map();
    this.tools = new Map();
    this.results = new Map();
    this.hasContent = false;

    this.body = el('div', { class: 'message-body' });
    this.root = el('div', { class: `message message-${role}` },
      el('div', { class: 'message-header' },
        el('div', { class: `message-avatar avatar-${role}`, html: role === 'user' ? icon('user', 13) : 'AS' }),
        el('span', { class: 'message-name', text: name }),
        el('span', { class: 'message-time', text: time }),
      ),
      this.body,
    );
    this.root.addEventListener('click', (e) => {
      const copy = e.target.closest('.code-copy');
      if (!copy) return;
      const code = copy.parentElement.querySelector('code');
      if (code && navigator.clipboard) {
        navigator.clipboard.writeText(code.textContent).then(() => {
          copy.textContent = 'Copied';
          setTimeout(() => { copy.textContent = 'Copy'; }, 1200);
        }).catch(() => {});
      }
    });
    if (role === 'assistant') this.showTyping();
  }

  touch() { this.onChange(this); }
  clearPlaceholder() {
    if (!this.hasContent) { this.body.replaceChildren(); this.hasContent = true; }
  }
  showTyping() {
    this.body.replaceChildren(el('div', { class: 'typing-indicator', 'aria-label': 'Assistant is thinking' }, el('span'), el('span'), el('span')));
  }

  appendText(delta) {
    this.clearPlaceholder();
    this.textContent += delta || '';
    if (!this.textNode) {
      this.textNode = el('div', { class: 'text-stream streaming-cursor' });
      this.textNode.style.whiteSpace = 'pre-wrap';
      this.body.append(this.textNode);
    }
    this.textNode.textContent = this.textContent;
    this.textNode.classList.add('streaming-cursor');
    this.touch();
  }
  endText() {
    if (!this.textNode) return;
    this.textNode.classList.remove('streaming-cursor');
    this.textNode.style.whiteSpace = '';
    this.textNode.innerHTML = renderMarkdown(this.textContent);
  }

  thinkingStart(id) {
    this.clearPlaceholder();
    const content = el('div', { class: 'thinking-content streaming-cursor' });
    const header = el('button', { class: 'thinking-header', type: 'button' }, el('span', { class: 'toggle-icon', html: '&#9660;' }), 'Thinking…');
    const root = el('div', { class: 'thinking-block streaming' }, header, content);
    collapsible(root, header);
    this.thinking.set(id, { root, content, header, text: '' });
    this.body.append(root);
    this.touch();
  }
  thinkingDelta(id, delta) {
    const block = this.thinking.get(id) || this.lastThinking();
    if (!block) return;
    block.text += delta || '';
    block.content.textContent = block.text;
    this.touch();
  }
  thinkingEnd(id) {
    const block = this.thinking.get(id) || this.lastThinking();
    if (!block) return;
    block.root.classList.remove('streaming');
    block.content.classList.remove('streaming-cursor');
    block.header.replaceChildren(el('span', { class: 'toggle-icon', html: '&#9660;' }), 'Thought');
    block.header.setAttribute('aria-expanded', String(!block.root.classList.contains('collapsed')));
  }
  lastThinking() { const values = [...this.thinking.values()]; return values[values.length - 1]; }

  toolStart(id, name) {
    this.clearPlaceholder();
    const args = el('div', { class: 'tool-call-args streaming-cursor' });
    const status = el('span', { class: 'tool-call-status running', text: 'running' });
    const header = el('div', { class: 'tool-call-header' }, el('span', { class: 'toggle-icon', html: '&#9660;' }), el('span', { class: 'tool-icon', html: icon('tool', 14) }), el('span', { class: 'tool-call-name', text: name }), status);
    const root = el('div', { class: 'tool-call' }, header, args);
    collapsible(root, header);
    this.tools.set(id, { root, args, status, name, argsText: '', resultText: '' });
    this.body.append(root);
    this.touch();
  }
  toolDelta(id, delta) {
    const tool = this.tools.get(id);
    if (!tool) return;
    tool.argsText += delta || '';
    tool.args.textContent = tryFormatJSON(tool.argsText);
    this.touch();
  }
  toolEnd(id) {
    const tool = this.tools.get(id);
    if (!tool) return;
    tool.args.classList.remove('streaming-cursor');
    tool.args.textContent = tryFormatJSON(tool.argsText);
  }
  resultStart(id, name) {
    this.clearPlaceholder();
    const content = el('div', { class: 'tool-result-content streaming-cursor' });
    const header = el('div', { class: 'tool-result-header' }, el('span', { class: 'toggle-icon', html: '&#9660;' }), `Result${name ? ` (${name})` : ''}`);
    const root = el('div', { class: 'tool-result' }, header, content);
    collapsible(root, header);
    this.results.set(id, { root, content, text: '' });
    this.body.append(root);
    this.touch();
  }
  resultDelta(id, delta) {
    const tool = this.tools.get(id);
    if (tool) tool.resultText += delta || '';
    const result = this.results.get(id);
    if (!result) return;
    result.text += delta || '';
    result.content.textContent = tool ? tool.resultText : result.text;
    this.touch();
  }
  resultEnd(id, state) {
    const result = this.results.get(id);
    if (result) {
      result.content.classList.remove('streaming-cursor');
      result.content.textContent = tryFormatJSON(result.content.textContent);
      if (result.content.textContent.length > 400) result.root.classList.add('collapsed');
      result.root.querySelector('.tool-result-header')?.setAttribute('aria-expanded', String(!result.root.classList.contains('collapsed')));
    }
    const tool = this.tools.get(id);
    if (tool) {
      const error = state === 'error';
      tool.status.className = `tool-call-status ${error ? 'error' : 'done'}`;
      tool.status.textContent = error ? 'error' : 'done';
    }
  }

  hint(source, text) {
    this.clearPlaceholder();
    this.body.append(el('div', { class: 'hint-block' }, el('span', { html: icon('bulb', 15) }), el('span', { text: `${source ? `[${source}] ` : ''}${text}` })));
    this.touch();
  }
  warn(text) {
    this.clearPlaceholder();
    this.body.append(el('div', { class: 'hint-block', text }));
    this.touch();
  }

  finish() {
    this.endText();
    for (const block of this.thinking.values()) { block.root.classList.remove('streaming'); block.content.classList.remove('streaming-cursor'); }
    for (const tool of this.tools.values()) tool.args.classList.remove('streaming-cursor');
    for (const result of this.results.values()) result.content.classList.remove('streaming-cursor');
    if (!this.hasContent) this.setEmpty('(No response)');
  }
  stop() {
    this.finish();
    if (!this.hasContent) this.setEmpty('(Stopped)');
  }
  setEmpty(label) {
    this.body.replaceChildren(el('span', { class: 'note-muted', text: label }));
  }
}
