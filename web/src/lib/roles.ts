/** 后台入口对应列表或详情 API 的读取权限，顺序用于选择登录后的落点。 */
const adminRoutes = [
  { path: '/admin/dashboard', permission: 'dashboard:read' },
  { path: '/admin/tickets', permission: 'ticket:read' },
  { path: '/admin/knowledge', permission: 'knowledge:read' },
  { path: '/admin/users', permission: 'user:manage' },
  { path: '/admin/roles', permission: 'user:manage' },
  { path: '/admin/audit', permission: 'audit:read' },
  { path: '/admin/config/system', permission: 'system:config' },
];

/** 按后台 API 的权限码匹配规则处理精确权限和前缀通配。 */
function grants(permissions: string[], required: string): boolean {
  return permissions.some(permission => (
    permission.endsWith('*')
      ? required.startsWith(permission.replace(/\*+$/, ''))
      : permission === required
  ));
}

/** 判断后台页面入口是否可用，具体操作由对应 API 检查实时权限。 */
export function canAccessAdminRoute(pathname: string, permissions: string[]): boolean {
  const route = adminRoutes.find(({ path }) => pathname === path || pathname.startsWith(`${path}/`));
  return !!route && grants(permissions, route.permission);
}

/** 登录后优先打开有权限的后台页面。 */
export function loginDestination(permissions: string[]): string {
  return adminRoutes.find(route => grants(permissions, route.permission))?.path ?? '/portal/chat';
}
