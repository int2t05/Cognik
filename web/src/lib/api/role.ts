import { apiFetch, apiFetchPage } from './client';
import { PAGE_SIZE } from './constants';

export interface Role { id: number; name: string; description: string; permissions: string[]; menu_ids?: number[]; }
export interface Menu { id: number; name: string; path: string; icon: string; parent_id: number; sort_order: number; }

export function getRoleList(page: number, pageSize = PAGE_SIZE) { return apiFetchPage<Role>(`/api/v1/admin/roles?page=${page}&page_size=${pageSize}`); }

// 分页读取授权选项，已有角色可能位于任意一页。
export async function getRoleOptions(): Promise<Role[]> {
  const pageSize = 100;
  const first = await getRoleList(1, pageSize);
  const remainingPages = Math.max(0, Math.ceil(first.total / pageSize) - 1);
  const pages = await Promise.all(Array.from({ length: remainingPages }, (_, index) => getRoleList(index + 2, pageSize)));
  return [first, ...pages].flatMap(page => page.items);
}
export function createRole(data: Record<string, unknown>) { return apiFetch<null>('/api/v1/admin/roles', { method: 'POST', body: JSON.stringify(data) }); }
export function updateRole(id: number, data: Record<string, unknown>) { return apiFetch<null>(`/api/v1/admin/roles/${id}`, { method: 'PUT', body: JSON.stringify(data) }); }
export function getRoleDetail(id: number) { return apiFetch<Role>(`/api/v1/admin/roles/${id}`); }
export function deleteRole(id: number) { return apiFetch<null>(`/api/v1/admin/roles/${id}`, { method: 'DELETE' }); }
export function updateRoleMenus(id: number, menuIds: number[]) { return apiFetch<null>(`/api/v1/admin/roles/${id}/menus`, { method: 'PUT', body: JSON.stringify({ menu_ids: menuIds }) }); }
export function getMenus() { return apiFetch<Menu[]>('/api/v1/admin/menus'); }
