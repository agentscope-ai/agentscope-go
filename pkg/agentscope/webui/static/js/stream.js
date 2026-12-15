// SSE client. Translates service events into MessageView method calls; the view
// owns all DOM. Returns a controller so the composer can stop the stream.

const EVENT_TYPES = [
  'reply_start', 'reply_end', 'model_call_start', 'model_call_end',
  'text_block_start', 'text_block_delta', 'text_block_end',
  'thinking_block_start', 'thinking_block_delta', 'thinking_block_end',
  'tool_call_start', 'tool_call_delta', 'tool_call_end',
  'tool_result_start', 'tool_result_text_delta', 'tool_result_data_delta', 'tool_result_end',
  'hint_block', 'require_user_confirm', 'exceed_max_iters', 'custom',
];

export function openStream({ sessionId, message, view, onConfirm, onEnd }) {
  const url = `/api/chat/stream?session_id=${encodeURIComponent(sessionId)}&message=${encodeURIComponent(message)}`;
  const source = new EventSource(url);
  let ended = false;
  const finish = () => {
    if (ended) return;
    ended = true;
    source.close();
    view.finish();
    onEnd();
  };

  const handle = (type, raw) => {
    let data;
    try { data = JSON.parse(raw); } catch { return; }
    switch (type) {
      case 'reply_start': view.clearPlaceholder(); break;
      case 'text_block_delta': view.appendText(data.delta); break;
      case 'text_block_end': view.endText(); break;
      case 'thinking_block_start': view.thinkingStart(data.block_id || 'current'); break;
      case 'thinking_block_delta': view.thinkingDelta(data.block_id || 'current', data.delta); break;
      case 'thinking_block_end': view.thinkingEnd(data.block_id || 'current'); break;
      case 'tool_call_start': view.toolStart(data.tool_call_id || data.id, data.tool_call_name || 'tool'); break;
      case 'tool_call_delta': view.toolDelta(data.tool_call_id, data.delta); break;
      case 'tool_call_end': view.toolEnd(data.tool_call_id); break;
      case 'tool_result_start': view.resultStart(data.tool_call_id, data.tool_call_name); break;
      case 'tool_result_text_delta': view.resultDelta(data.tool_call_id, data.delta); break;
      case 'tool_result_end': view.resultEnd(data.tool_call_id, data.state); break;
      case 'hint_block': view.hint(data.source, typeof data.hint === 'string' ? data.hint : JSON.stringify(data.hint)); break;
      case 'exceed_max_iters': view.warn('Maximum iterations exceeded'); break;
      case 'require_user_confirm': onConfirm(data); break;
      case 'reply_end': finish(); break;
      default:
        if (data.delta && type !== 'message') view.appendText(data.delta);
    }
  };

  source.onmessage = (e) => handle('message', e.data);
  for (const type of EVENT_TYPES) source.addEventListener(type, (e) => handle(type, e.data));
  source.onerror = finish;

  return {
    sessionId,
    stop() {
      if (ended) return;
      ended = true;
      source.close();
      view.stop();
      onEnd();
    },
  };
}
