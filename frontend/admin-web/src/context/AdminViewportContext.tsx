import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from 'react';

export type ViewMode = 'auto' | 'mobile' | 'desktop';

export const ADMIN_VIEW_MODE_KEY = 'wh_admin_view_mode';
export const MOBILE_BREAKPOINT_QUERY = '(max-width: 768px)';

interface AdminViewportContextValue {
  mode: ViewMode;
  isMobileMedia: boolean;
  isMobileView: boolean;
  setMode: (next: ViewMode) => void;
}

const AdminViewportContext = createContext<AdminViewportContextValue>({
  mode: 'auto',
  isMobileMedia: false,
  isMobileView: false,
  setMode: () => {},
});

/** 解析存储的显示模式偏好，非法或空值统一回退为跟随屏幕自动切换。 */
export function parseViewMode(raw: unknown): ViewMode {
  return raw === 'mobile' || raw === 'desktop' || raw === 'auto' ? raw : 'auto';
}

/** 安全读取本地保存的显示模式偏好，兼容受限沙盒或存储异常。 */
export function readStoredViewMode(): ViewMode {
  if (typeof window === 'undefined') return 'auto';
  try {
    return parseViewMode(window.localStorage.getItem(ADMIN_VIEW_MODE_KEY));
  } catch {
    return 'auto';
  }
}

/** 读取当前视口是否命中 <= 768px 移动端断点；在无 matchMedia 的精简单测沙盒中回退为桌面态。 */
export function readIsMobileMedia(): boolean {
  if (typeof window === 'undefined') return false;
  if (typeof window.matchMedia === 'function') {
    return window.matchMedia(MOBILE_BREAKPOINT_QUERY).matches;
  }
  return typeof window.innerWidth === 'number' ? window.innerWidth <= 768 : false;
}

/** 根据用户偏好与视口媒体查询解析当前生效的形态。 */
export function resolveIsMobileView(mode: ViewMode, isMobileMedia: boolean): boolean {
  if (mode === 'mobile') return true;
  if (mode === 'desktop') return false;
  return isMobileMedia;
}

export function AdminViewportProvider({ children }: { children: ReactNode }) {
  const [mode, setModeState] = useState<ViewMode>(readStoredViewMode);
  const [isMobileMedia, setIsMobileMedia] = useState<boolean>(readIsMobileMedia);

  const isMobileView = resolveIsMobileView(mode, isMobileMedia);

  useEffect(() => {
    if (typeof document === 'undefined') return;
    document.documentElement.dataset.viewport = isMobileView ? 'mobile' : 'desktop';
  }, [isMobileView]);

  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return;
    const media = window.matchMedia(MOBILE_BREAKPOINT_QUERY);
    const onChange = (event: MediaQueryListEvent) => setIsMobileMedia(event.matches);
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
        setModeState('auto');
        return;
      }
      if (event.key === ADMIN_VIEW_MODE_KEY) {
        setModeState(parseViewMode(event.newValue));
      }
    };
    window.addEventListener('storage', onStorage);
    return () => window.removeEventListener('storage', onStorage);
  }, []);

  const setMode = useCallback((next: ViewMode) => {
    const normalized = parseViewMode(next);
    setModeState(normalized);
    if (typeof window !== 'undefined') {
      try {
        window.localStorage.setItem(ADMIN_VIEW_MODE_KEY, normalized);
      } catch {
        // 存储不可用时保留内存态生效。
      }
    }
  }, []);

  const value = useMemo<AdminViewportContextValue>(
    () => ({ mode, isMobileMedia, isMobileView, setMode }),
    [mode, isMobileMedia, isMobileView, setMode],
  );

  return (
    <AdminViewportContext.Provider value={value}>
      {children}
    </AdminViewportContext.Provider>
  );
}

/** 读取当前管理后台视图形态与手动切换方法。 */
export function useAdminViewport(): AdminViewportContextValue {
  return useContext(AdminViewportContext);
}
