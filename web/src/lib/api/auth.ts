import { apiFetch } from './client';
import type { Menu } from '@/hooks/useAuth';
import type { StoredAuth } from '@/lib/token-store';

/** 修改当前用户密码。 */
export function changePassword(old_password: string, new_password: string) {
  return apiFetch<null>('/api/v1/auth/me/change-password', { method: 'POST', body: JSON.stringify({ old_password, new_password }) });
}

/** 撤销当前会话。访问令牌过期时，仍可用刷新令牌退出。 */
export function revokeSession(refresh_token: string) {
  return apiFetch<null>('/api/v1/auth/me/logout', { method: 'POST', body: JSON.stringify({ refresh_token }) });
}

/** 验证并恢复选中的历史会话，失败时保留当前会话。 */
export function refreshSession(refresh_token: string) {
  return apiFetch<{
    access_token: string;
    refresh_token: string;
    user: StoredAuth['user'];
    roles: string[];
    permissions: string[];
    menus: Menu[];
  }>('/api/v1/auth/refresh', { method: 'POST', body: JSON.stringify({ refresh_token }) }, false);
}
