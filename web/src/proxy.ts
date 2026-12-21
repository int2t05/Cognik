/** 路由守卫 — JWT 认证 + RBAC + Token 自动续期。 */

import { NextResponse } from 'next/server';
import type { NextRequest } from 'next/server';
import { canAccessAdminRoute } from '@/lib/roles';
import { decodeJwtPayload, isTokenExpired } from '@/lib/auth';

const PUBLIC_PATHS = ['/login'];
const ADMIN_PATH = '/admin';

async function refreshAccessToken(refreshToken: string, requestUrl: string): Promise<string | null> {
  try {
    const apiUrl = new URL('/api/v1/auth/refresh', requestUrl);
    const res = await fetch(apiUrl.toString(), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ refresh_token: refreshToken }),
    });
    if (!res.ok) return null;
    const json = await res.json();
    return json?.data?.access_token || null;
  } catch {
    return null;
  }
}

export default async function proxy(request: NextRequest) {
  const { pathname } = request.nextUrl;
  let accessToken = request.cookies.get('access_token')?.value;
  const refreshToken = request.cookies.get('refresh_token')?.value;

  if (PUBLIC_PATHS.includes(pathname)) {
    if (accessToken && !isTokenExpired(accessToken)) {
      return NextResponse.redirect(new URL('/portal/chat', request.url));
    }
    return NextResponse.next();
  }

  if (pathname.startsWith('/_next') || pathname.startsWith('/favicon') || pathname.match(/\.(svg|png|jpg|css)$/)) {
    return NextResponse.next();
  }

  let renewed = false;
  if (!accessToken || isTokenExpired(accessToken)) {
    accessToken = refreshToken ? (await refreshAccessToken(refreshToken, request.url) ?? undefined) : undefined;
    if (!accessToken) {
      const response = NextResponse.redirect(new URL('/login', request.url));
      response.cookies.delete('access_token');
      response.cookies.delete('refresh_token');
      return response;
    }
    renewed = true;
  }

  const permissions = decodeJwtPayload(accessToken)?.permissions;
  const isAdminPath = pathname === ADMIN_PATH || pathname.startsWith(`${ADMIN_PATH}/`);
  const permissionCodes = Array.isArray(permissions) ? permissions.filter(code => typeof code === 'string') : [];
  const adminDenied = isAdminPath && !canAccessAdminRoute(pathname, permissionCodes);
  const response = adminDenied ? NextResponse.redirect(new URL('/portal/chat', request.url)) : NextResponse.next();
  if (renewed) {
    response.cookies.set('access_token', accessToken, { path: '/', sameSite: 'lax', secure: request.nextUrl.protocol === 'https:' });
  }

  return response;
}

export const config = {
  matcher: ['/((?!api|_next/static|_next/image).*)'],
};
