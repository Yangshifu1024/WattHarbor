import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from 'react';
import { ConfigProvider, theme } from 'antd';
import zhCN from 'antd/locale/zh_CN';

export type ThemeMode = 'system' | 'light' | 'dark';
export type ResolvedTheme = 'light' | 'dark';

export const ADMIN_THEME_KEY = 'wh_admin_theme';
export const DARK_MEDIA_QUERY = '(prefers-color-scheme: dark)';

interface AdminThemeContextValue {
  mode: ThemeMode;
  resolved: ResolvedTheme;
  setMode: (next: ThemeMode) => void;
}

const AdminThemeContext = createContext<AdminThemeContextValue>({
  mode: 'system',
  resolved: 'light',
  setMode: () => {},
});

/** 解析存储的主题偏好，非法或空值统一回退为跟随系统。 */
export function parseThemeMode(raw: unknown): ThemeMode {
  return raw === 'light' || raw === 'dark' || raw === 'system' ? raw : 'system';
}

/** 安全读取本地保存的主题偏好，兼容受限沙盒或存储异常。 */
export function readStoredThemeMode(): ThemeMode {
  if (typeof window === 'undefined') return 'system';
  try {
    return parseThemeMode(window.localStorage.getItem(ADMIN_THEME_KEY));
  } catch {
    return 'system';
  }
}

/** 读取设备当前系统深浅色偏好；不支持 matchMedia 时默认返回浅色。 */
export function readSystemTheme(): ResolvedTheme {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return 'light';
  }
  return window.matchMedia(DARK_MEDIA_QUERY).matches ? 'dark' : 'light';
}

/** 将用户偏好与系统主题解析为实际应用的亮/暗主题。 */
export function resolveThemeMode(mode: ThemeMode, systemTheme: ResolvedTheme): ResolvedTheme {
  return mode === 'system' ? systemTheme : mode;
}

/** 将实际主题写入文档根节点属性、colorScheme 与浏览器状态栏 theme-color。 */
export function applyDocumentTheme(resolved: ResolvedTheme): void {
  if (typeof document === 'undefined') return;
  const root = document.documentElement;
  root.dataset.theme = resolved;
  root.style.colorScheme = resolved;
  const meta = document.querySelector('meta[name="theme-color"]');
  if (meta) {
    meta.setAttribute('content', resolved === 'dark' ? '#141414' : '#1677ff');
  }
}

export function AdminThemeProvider({ children }: { children: ReactNode }) {
  const [mode, setModeState] = useState<ThemeMode>(readStoredThemeMode);
  const [systemTheme, setSystemTheme] = useState<ResolvedTheme>(readSystemTheme);

  const resolved = resolveThemeMode(mode, systemTheme);

  useEffect(() => {
    applyDocumentTheme(resolved);
  }, [resolved]);

  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return;
    const media = window.matchMedia(DARK_MEDIA_QUERY);
    const update = (matches: boolean) => setSystemTheme(matches ? 'dark' : 'light');
    update(media.matches);
    const onChange = (event: MediaQueryListEvent) => update(event.matches);
    if (typeof media.addEventListener === 'function') {
      media.addEventListener('change', onChange);
      return () => media.removeEventListener('change', onChange);
    }
    if (typeof media.addListener === 'function') {
      media.addListener(onChange);
      return () => media.removeListener(onChange);
    }
    return undefined;
  }, []);

  useEffect(() => {
    if (typeof window === 'undefined') return;
    const onStorage = (event: StorageEvent) => {
      if (event.key === null) {
        setModeState('system');
        return;
      }
      if (event.key === ADMIN_THEME_KEY) {
        setModeState(parseThemeMode(event.newValue));
      }
    };
    window.addEventListener('storage', onStorage);
    return () => window.removeEventListener('storage', onStorage);
  }, []);

  const setMode = useCallback((next: ThemeMode) => {
    const normalized = parseThemeMode(next);
    setModeState(normalized);
    if (typeof window !== 'undefined') {
      try {
        window.localStorage.setItem(ADMIN_THEME_KEY, normalized);
      } catch {
        // 存储不可用时保持内存态生效。
      }
    }
  }, []);

  const value = useMemo<AdminThemeContextValue>(
    () => ({ mode, resolved, setMode }),
    [mode, resolved, setMode],
  );

  const antdTheme = useMemo(
    () => ({
      algorithm: resolved === 'dark' ? theme.darkAlgorithm : theme.defaultAlgorithm,
      token: {
        colorPrimary: '#1677ff',
        borderRadius: 6,
        ...(resolved === 'dark' ? { colorBgLayout: '#0a0d12' } : {}),
      },
      components:
        resolved === 'dark'
          ? {
              Menu: { darkItemBg: '#0f141c', darkSubMenuItemBg: '#0a0e14' },
              Layout: { siderBg: '#0f141c', headerBg: '#141414' },
            }
          : {
              Layout: { siderBg: '#001529', headerBg: '#ffffff' },
            },
    }),
    [resolved],
  );

  return (
    <AdminThemeContext.Provider value={value}>
      <ConfigProvider locale={zhCN} theme={antdTheme}>
        {children}
      </ConfigProvider>
    </AdminThemeContext.Provider>
  );
}

export function useAdminTheme(): AdminThemeContextValue {
  return useContext(AdminThemeContext);
}
