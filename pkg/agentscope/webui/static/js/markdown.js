// Safe, dependency-free Markdown rendering. Input is HTML-escaped FIRST, so
// every transform below operates on neutralised text; only http(s) links and a
// fixed set of block/inline constructs are re-introduced as markup.

import { escapeHtml } from './dom.js';

function inline(src) {
  let out = src;
  out = out.replace(/`([^`]+)`/g, (_, code) => `<code>${code}</code>`);
  out = out.replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>');
  out = out.replace(/(^|[^*])\*([^*\n]+)\*/g, '$1<em>$2</em>');
  out = out.replace(/\[([^\]]+)\]\((https?:\/\/[^)\s]+)\)/g, (_, text, url) => `<a href="${url}" target="_blank" rel="noopener noreferrer">${text}</a>`);
  return out;
}

export function renderMarkdown(text) {
  if (!text) return '';
  const escaped = escapeHtml(text);
  const blocks = [];
  // Stash fenced code so inner lines are not treated as markdown.
  const withCode = escaped.replace(/```(\w*)\n?([\s\S]*?)```/g, (_, lang, code) => {
    const idx = blocks.push(`<div class="code-wrap"><span class="code-lang">${lang || 'text'}</span><button class="code-copy" type="button">Copy</button><pre><code class="lang-${lang}">${code.replace(/\n$/, '')}</code></pre></div>`) - 1;
    return `\u0000CODE${idx}\u0000`;
  });

  const lines = withCode.split('\n');
  const html = [];
  let list = null; // 'ul' | 'ol'
  let quote = [];
  let para = [];

  const flushPara = () => { if (para.length) { html.push(`<p>${inline(para.join(' '))}</p>`); para = []; } };
  const flushList = () => { if (list) { html.push(`</${list}>`); list = null; } };
  const flushQuote = () => { if (quote.length) { html.push(`<blockquote>${inline(quote.join(' '))}</blockquote>`); quote = []; } };
  const flushAll = () => { flushPara(); flushList(); flushQuote(); };

  for (const raw of lines) {
    const line = raw;
    const codeMatch = line.match(/^\u0000CODE(\d+)\u0000$/);
    if (codeMatch) { flushAll(); html.push(blocks[+codeMatch[1]]); continue; }
    if (!line.trim()) { flushAll(); continue; }
    const heading = line.match(/^(#{1,3})\s+(.*)$/);
    if (heading) { flushAll(); const lvl = heading[1].length; html.push(`<h${lvl}>${inline(heading[2])}</h${lvl}>`); continue; }
    if (/^(-{3,}|\*{3,})$/.test(line.trim())) { flushAll(); html.push('<hr>'); continue; }
    const quoteMatch = line.match(/^&gt;\s?(.*)$/);
    if (quoteMatch) { flushPara(); flushList(); quote.push(quoteMatch[1]); continue; }
    const ul = line.match(/^\s*[-*]\s+(.*)$/);
    const ol = line.match(/^\s*\d+\.\s+(.*)$/);
    if (ul || ol) {
      flushPara(); flushQuote();
      const kind = ul ? 'ul' : 'ol';
      if (list !== kind) { flushList(); html.push(`<${kind}>`); list = kind; }
      html.push(`<li>${inline((ul || ol)[1])}</li>`);
      continue;
    }
    if (line.includes('|') && /^\s*\|?[\s:|-]+\|?\s*$/.test(line) && line.includes('-')) { continue; } // table separator
    if (line.trim().startsWith('|') && line.trim().endsWith('|')) {
      flushPara(); flushList(); flushQuote();
      const cells = line.trim().slice(1, -1).split('|').map((c) => c.trim());
      const prev = html[html.length - 1];
      if (prev && prev.startsWith('<table>')) {
        html[html.length - 1] = prev.replace('</table>', `<tr>${cells.map((c) => `<td>${inline(c)}</td>`).join('')}</tr></table>`);
      } else {
        html.push(`<table><tr>${cells.map((c) => `<th>${inline(c)}</th>`).join('')}</tr></table>`);
      }
      continue;
    }
    flushList(); flushQuote();
    para.push(line);
  }
  flushAll();
  return html.join('');
}

export function tryFormatJSON(text) {
  if (!text) return text;
  try { return JSON.stringify(JSON.parse(text), null, 2); } catch { return text; }
}
