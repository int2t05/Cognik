import { apiFetch, apiFetchPage } from './client';
import { PAGE_SIZE } from './constants';

export interface MessageItem { id: number; title: string; content: string; type: string; related_type: string; related_id: number; is_read: boolean; created_at: string; }

const MESSAGE_PATHS = {
  list: '/api/v1/portal/messages',
  unreadCount: '/api/v1/portal/messages/unread-count',
  readAll: '/api/v1/portal/messages/read-all',
  markRead: (id: number) => `/api/v1/portal/messages/${id}/read`,
} as const;

export function getMessages(page: number, type?: string) {
  let url = `${MESSAGE_PATHS.list}?page=${page}&page_size=${PAGE_SIZE}`;
  if (type) url += `&type=${encodeURIComponent(type)}`;
  return apiFetchPage<MessageItem>(url);
}
export function markAsRead(id: number) { return apiFetch<{ unread_count: number }>(MESSAGE_PATHS.markRead(id), { method: 'PUT' }); }
export function markAllRead() { return apiFetch<{ affected: number }>(MESSAGE_PATHS.readAll, { method: 'PUT' }); }

/** 查询当前账号的未读消息数。 */
export function getUnreadCount() {
  return apiFetch<{ count: number }>(MESSAGE_PATHS.unreadCount);
}
