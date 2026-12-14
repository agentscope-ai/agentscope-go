import { installDOM } from './dom-shim.js';

installDOM();
global.requestAnimationFrame = (fn) => setTimeout(fn, 0);
global.CSS = { escape: (s) => String(s).replace(/[^a-zA-Z0-9_-]/g, '\\$&') };

class MockEventSource {
  constructor(url) { this.url = url; this.listeners = {}; this.closed = false; global.__es.push(this); }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  close() { this.closed = true; }
  emit(type, data) {
    const payload = JSON.stringify(data);
    if (type === 'message' && this.onmessage) this.onmessage({ data: payload });
    for (const fn of this.listeners[type] || []) fn({ data: payload });
  }
}
global.__es = [];
global.EventSource = MockEventSource;
