/** AuthContext — 全局认证状态管理。 */

'use client';
import {
  createContext,
  useContext,
  useState,
  useCallback,
  useEffect,
  useSyncExternalStore,
  type ReactNode,
} from 'react';
import { setTokenGetter } from '@/lib/api/client';
import { currentAccessToken, readAuth, writeAuth } from '@/lib/token-store';
import type { StoredAuth } from '@/lib/token-store';

interface User {
  id: number;
  username: string;
  real_name: string;
  phone: string;
  email: string;
}

export interface Menu {
  id: number;
  name: string;
  path: string;
  icon: string;
  parent_id: number;
  sort_order: number;
  children?: Menu[];
}

interface AuthState {
  token: string | null;
  refreshToken: string | null;
  user: User | null;
  roles: string[];
  permissions: string[];
  menus: Menu[];
  isLoggedIn: boolean;
}

interface AuthContextValue extends AuthState {
  login: (token: string, refreshToken: string, user: User, roles: string[], permissions: string[], menus: Menu[]) => void;
  clearSession: () => void;
  hasPermission: (perm: string) => boolean;
  setTokens: (accessToken: string, refreshToken: string) => void;
}

const AuthContext = createContext<AuthContextValue | null>(null);

// EMPTY_AUTH 空认证状态——SSR 与 hydration 首帧一致，避免 localStorage 读取导致水合不匹配。
const EMPTY_AUTH: AuthState = {
  token: null, refreshToken: null, user: null,
  roles: [], permissions: [], menus: [], isLoggedIn: false,
};

// 服务端和水合首帧使用空状态，浏览器接管后读取本地会话。
const subscribeHydration = () => () => {};
const clientSnapshot = () => true;
const serverSnapshot = () => false;

function loadAuthState(): AuthState {
  const stored = readAuth();
  if (stored) {
    return { ...stored, menus: (stored.menus || []) as Menu[], isLoggedIn: !!stored.token };
  }
  return EMPTY_AUTH;
}

function persistAuth(state: AuthState) {
  writeAuth(state as StoredAuth);
}

export function AuthProvider({ children }: { children: ReactNode }) {
  const hydrated = useSyncExternalStore(subscribeHydration, clientSnapshot, serverSnapshot);
  const [session, setSession] = useState<AuthState | null>(null);
  const state = session ?? (hydrated ? loadAuthState() : EMPTY_AUTH);

  // 同步 token/refreshToken 到 cookie（供 middleware 读取）
  useEffect(() => {
    if (!hydrated) return;
    if (state.token) {
      document.cookie = `access_token=${currentAccessToken(state.token, state.refreshToken)}; path=/; SameSite=Lax; max-age=604800`;
      if (state.refreshToken) {
        document.cookie = `refresh_token=${state.refreshToken}; path=/; SameSite=Lax; max-age=604800`;
      }
    } else {
      document.cookie = 'access_token=; path=/; SameSite=Lax; max-age=0';
      document.cookie = 'refresh_token=; path=/; SameSite=Lax; max-age=0';
    }
  }, [hydrated, state.token, state.refreshToken]);

  const login = useCallback(
    (token: string, refreshToken: string, user: User, roles: string[], permissions: string[], menus: Menu[]) => {
      const newState: AuthState = { token, refreshToken, user, roles, permissions, menus, isLoggedIn: true };
      // 同步写 cookie——router.push 触发中间件校验时必须能读到 token
      document.cookie = `access_token=${token}; path=/; SameSite=Lax; max-age=604800`;
      document.cookie = `refresh_token=${refreshToken}; path=/; SameSite=Lax; max-age=604800`;
      setTokenGetter(() => currentAccessToken(token, refreshToken));
      setSession(newState);
      persistAuth(newState);
    },
    []
  );

  const clearSession = useCallback(() => {
    document.cookie = 'access_token=; path=/; SameSite=Lax; max-age=0';
    document.cookie = 'refresh_token=; path=/; SameSite=Lax; max-age=0';
    setTokenGetter(() => null);
    setSession(EMPTY_AUTH);
    persistAuth(EMPTY_AUTH);
  }, []);

  const setTokens = useCallback(
    (accessToken: string, refreshToken: string) => {
      document.cookie = `access_token=${accessToken}; path=/; SameSite=Lax; max-age=604800`;
      setTokenGetter(() => currentAccessToken(accessToken, refreshToken));
      const next = { ...state, token: accessToken, refreshToken };
      persistAuth(next);
      setSession(next);
    },
    [state]
  );

  const hasPermission = useCallback(
    (perm: string) => state.permissions.includes(perm),
    [state.permissions]
  );

  return (
    <AuthContext.Provider value={{ ...state, login, clearSession, hasPermission, setTokens }}>
      {children}
    </AuthContext.Provider>
  );
}

export function useAuth(): AuthContextValue {
  const ctx = useContext(AuthContext);
  // 在 SSR 阶段或 AuthProvider 未挂载时返回安全默认值
  if (!ctx) {
    if (typeof window === 'undefined') {
      return { token: null, refreshToken: null, user: null, roles: [], permissions: [], menus: [], isLoggedIn: false, login: () => {}, clearSession: () => {}, hasPermission: () => false, setTokens: () => {} };
    }
    throw new Error('useAuth 必须在 AuthProvider 内');
  }
  return ctx;
}
