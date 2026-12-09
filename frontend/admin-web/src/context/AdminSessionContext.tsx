import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from 'react';
import {
  ADMIN_PROFILE_KEY,
  ADMIN_SESSION_EPOCH_KEY,
  ADMIN_SESSION_EVENT,
  ADMIN_TOKEN_KEY,
  type SessionProfile,
} from '../api/session';
import { holdsPermission } from '../utils/adminPermissions';

export interface AdminSessionSnapshot {
  token: string | null;
  profile: SessionProfile | null;
  permissions: Set<string>;
  sessionEpoch: string | null;
  hasPermission: (required: string | readonly string[]) => boolean;
}

function parseProfileFromStorage(): SessionProfile | null {
  try {
    const raw = localStorage.getItem(ADMIN_PROFILE_KEY);
    if (!raw) return null;
    const parsed = JSON.parse(raw) as unknown;
    return parsed && typeof parsed === 'object' ? (parsed as SessionProfile) : null;
  } catch {
    return null;
  }
}

function readSnapshot(): Omit<AdminSessionSnapshot, 'hasPermission'> {
  let token: string | null = null;
  let sessionEpoch: string | null = null;
  try {
    token = localStorage.getItem(ADMIN_TOKEN_KEY);
    sessionEpoch = localStorage.getItem(ADMIN_SESSION_EPOCH_KEY);
  } catch {
    token = null;
    sessionEpoch = null;
  }
  const profile = parseProfileFromStorage();
  const perms = Array.isArray(profile?.permissions)
    ? profile.permissions.filter((code): code is string => typeof code === 'string' && code.length > 0)
    : [];
  return {
    token,
    profile,
    permissions: new Set(perms),
    sessionEpoch,
  };
}

const AdminSessionContext = createContext<AdminSessionSnapshot | null>(null);

export function AdminSessionProvider({ children }: { children: ReactNode }) {
  const [snapshot, setSnapshot] = useState(readSnapshot);

  useEffect(() => {
    const sync = () => setSnapshot(readSnapshot());
    window.addEventListener('storage', sync);
    window.addEventListener(ADMIN_SESSION_EVENT, sync);
    return () => {
      window.removeEventListener('storage', sync);
      window.removeEventListener(ADMIN_SESSION_EVENT, sync);
    };
  }, []);

  const hasPermission = useCallback(
    (required: string | readonly string[]) => holdsPermission(snapshot.permissions, required),
    [snapshot.permissions],
  );

  const value = useMemo<AdminSessionSnapshot>(
    () => ({ ...snapshot, hasPermission }),
    [snapshot, hasPermission],
  );

  return <AdminSessionContext.Provider value={value}>{children}</AdminSessionContext.Provider>;
}

/**
 * useAdminSession 返回当前管理端会话快照与权限校验函数。
 * 在未被 AdminSessionProvider 包裹的轻量单测环境下自动回退读取当前存储，保证兼容性。
 */
export function useAdminSession(): AdminSessionSnapshot {
  const ctx = useContext(AdminSessionContext);
  if (ctx) return ctx;
  const fallback = readSnapshot();
  return {
    ...fallback,
    hasPermission: (required: string | readonly string[]) => holdsPermission(fallback.permissions, required),
  };
}
