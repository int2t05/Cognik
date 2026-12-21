import { describe, expect, it } from 'vitest';
import { createSessionStream, reduceStreamEvent } from '../reducer';
import type { SessionStream } from '../types';

describe('回复快照恢复', () => {
  it('用持久化内容替换断线前的局部回复，再追加后续事件', () => {
    let state: SessionStream = {
      ...createSessionStream(),
      status: 'streaming',
      lastSeq: 12,
      messages: [{ id: 'local', messageId: 17, role: 'assistant', status: 'streaming', parts: [{ type: 'text', content: '已保存，局部输出' }] }],
    };
    state = reduceStreamEvent(state, {
      type: 'snapshot', message_id: 17, seq: 9,
      snapshot: { id: 17, role: 'assistant', status: 'generating', created_at: '', error: '', parts: '[{"type":"text","content":"已保存，"}]' },
    });
    state = reduceStreamEvent(state, { type: 'token', message_id: 17, seq: 10, content: '后续输出' });
    state = reduceStreamEvent(state, { type: 'token', message_id: 17, seq: 10, content: '后续输出' });
    expect(state.messages[0].id).toBe('local');
    expect(state.messages[0].parts).toEqual([{ type: 'text', content: '已保存，后续输出' }]);
    expect(reduceStreamEvent(state, { type: 'token', message_id: 16, seq: 11, content: '上一轮' })).toBe(state);
  });
});
