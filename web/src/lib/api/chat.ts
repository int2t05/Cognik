import { apiFetch, getBaseUrl } from './client';
import type { Feedback, Thread, ThreadDetail } from '@/lib/types';

// Thread 增删改查
export function createThread(title?: string, libraryId = 0) {
  return apiFetch<Thread>('/api/v1/portal/threads', { method: 'POST', body: JSON.stringify({ title, library_id: libraryId }) });
}
export function listThreads() {
  return apiFetch<Thread[]>('/api/v1/portal/threads');
}
export function getThreadDetail(id: number) {
  return apiFetch<ThreadDetail>(`/api/v1/portal/threads/${id}`);
}

export type ToolCallStatus = 'running' | 'succeeded' | 'failed' | 'rejected' | 'cancelled' | 'interrupted';

export interface ToolCallTracePage {
  model_usage?: ThreadDetail['model_usage'];
  items: {
    id: number;
    tool: string;
    parent_invocation_id?: string;
    status: ToolCallStatus;
    started_at: string;
  }[];
  next_after_id: number | null;
}

/** 读取此会话的脱敏工具记录。 */
export function listThreadToolCalls(threadId: number, afterId: number) {
  return apiFetch<ToolCallTracePage>(`/api/v1/portal/threads/${threadId}/tool-calls?after_id=${afterId}`);
}
export function deleteThread(id: number) {
  return apiFetch<null>(`/api/v1/portal/threads/${id}`, { method: 'DELETE' });
}
export function updateThread(id: number, title: string) {
  return apiFetch<null>(`/api/v1/portal/threads/${id}`, { method: 'PATCH', body: JSON.stringify({ title }) });
}

/** 写入已保存回复的反馈，0 撤销已有反馈。 */
export function setReplyFeedback(threadId: number, messageId: number, feedback: Feedback) {
  return apiFetch<null>(`/api/v1/portal/threads/${threadId}/messages/${messageId}/feedback`, {
    method: 'PUT', body: JSON.stringify({ feedback }),
  });
}

// 流式问答使用与其他 API 相同的出口，默认走前端同源代理。
export const streamUrl = (id: number) => `${getBaseUrl()}/api/v1/portal/threads/${id}/stream`;
export const resumeUrl = (id: number, messageId: number) => `${streamUrl(id)}?message_id=${messageId}`;
export function cancelGeneration(id: number) {
  return apiFetch<null>(`/api/v1/portal/threads/${id}/cancel`, { method: 'POST' });
}
