/** useAccountSwitcher 历史登录会话管理，用刷新令牌恢复已保存的登录。 */
'use client';

import { useCallback, useEffect, useSyncExternalStore } from 'react';
import { useAuth } from './useAuth';
import { refreshSession, revokeSession } from '@/lib/api/auth';
import { STORAGE_KEY, MAX_ACCOUNTS, EXPIRE_MS, type SavedAccount } from '@/lib/account-store';

const ACCOUNTS_EVENT = 'cognik-accounts-change';

function loadAccounts(): SavedAccount[] {
  if (typeof window === 'undefined') return [];
  try {
    const raw = localStorage.getItem(STORAGE_KEY);
    return raw ? JSON.parse(raw) : [];
  } catch {
    return [];
  }
}

function saveAccounts(accounts: SavedAccount[]) {
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(accounts.slice(0, MAX_ACCOUNTS)));
  } catch { /* ignore */ }
}

/** 缓存快照引用，避免 useSyncExternalStore 因每次新数组引用触发无限重渲染。 */
let cachedRaw: string | null | undefined = undefined;
let cachedSnapshot: SavedAccount[] = [];

function subscribeAccounts(cb: () => void): () => void {
  window.addEventListener(ACCOUNTS_EVENT, cb);
  window.addEventListener('storage', cb);
  return () => {
    window.removeEventListener(ACCOUNTS_EVENT, cb);
    window.removeEventListener('storage', cb);
  };
}

function getAccountsSnapshot(): SavedAccount[] {
  if (typeof window === 'undefined') return [];
  const raw = localStorage.getItem(STORAGE_KEY);
  if (raw === cachedRaw) return cachedSnapshot;
  cachedRaw = raw;
  const all: SavedAccount[] = raw ? JSON.parse(raw) : [];
  const now = Date.now();
  cachedSnapshot = all
    .filter((a) => now - a.savedAt < EXPIRE_MS)
    .sort((a, b) => b.savedAt - a.savedAt);
  return cachedSnapshot;
}

function getAccountsServerSnapshot(): SavedAccount[] {
  return [];
}

/** 保存当前登录会话到历史列表（去重、7 天过期自动清除）。 */
export function useAccountSwitcher() {
  const { user, refreshToken, login, clearSession } = useAuth();
  const accounts = useSyncExternalStore(subscribeAccounts, getAccountsSnapshot, getAccountsServerSnapshot);

  // 清理过期账号（在 effect 中写 localStorage，不在 render 中产生副作用）
  useEffect(() => {
    const all = loadAccounts();
    if (all.length !== accounts.length) {
      saveAccounts(accounts);
      window.dispatchEvent(new Event(ACCOUNTS_EVENT));
    }
  }, [accounts]);

  /** 删除单条记录并立即刷新列表。 */
  const removeAccount = useCallback((username: string) => {
    const all = loadAccounts().filter((a) => a.username !== username);
    saveAccounts(all);
    window.dispatchEvent(new Event(ACCOUNTS_EVENT));
  }, []);

  /** 先恢复选中的会话，再切换界面。网络错误保留当前会话。 */
  const switchTo = useCallback(
    async (account: SavedAccount) => {
      if (!account.refreshToken || Date.now() - account.savedAt > EXPIRE_MS) {
        removeAccount(account.username);
        return false;
      }
      try {
        const next = await refreshSession(account.refreshToken);
        login(next.access_token, next.refresh_token, next.user, next.roles, next.permissions, next.menus);
      } catch (err: unknown) {
        const code = (err as { code?: number })?.code;
        if (code !== 10001 && code !== 10002) throw err;
        removeAccount(account.username);
        return false;
      }
      return true;
    },
    [login, removeAccount],
  );

  /** 清理已在服务端失效的当前账号及本地记录。 */
  const forgetCurrent = useCallback(() => {
    if (user) removeAccount(user.username);
    clearSession();
  }, [clearSession, removeAccount, user]);

  const logout = useCallback(async () => {
    if (refreshToken) await revokeSession(refreshToken);
    forgetCurrent();
  }, [forgetCurrent, refreshToken]);

  return { accounts, switchTo, removeAccount, addAccount: clearSession, forgetCurrent, logout };
}
