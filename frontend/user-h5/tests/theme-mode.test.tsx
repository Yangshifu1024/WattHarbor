import { act, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { SessionProvider } from '../src/api/SessionContext';
import { PowerCurve } from '../src/components/PowerCurve';
import { DARK_MEDIA_QUERY, H5_THEME_KEY, ThemeProvider } from '../src/context/ThemeContext';
import { ProfilePage } from '../src/pages/ProfilePage';

type MediaListener = (event: MediaQueryListEvent) => void;

function createMatchMediaController(initialDark: boolean) {
  let darkMatches = initialDark;
  const listeners = new Set<MediaListener>();

  Object.defineProperty(window, 'matchMedia', {
    writable: true,
    value: vi.fn().mockImplementation((query: string) => ({
      get matches() {
        return query === DARK_MEDIA_QUERY ? darkMatches : false;
      },
      media: query,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn((type: string, cb: MediaListener) => {
        if (type === 'change' && query === DARK_MEDIA_QUERY) listeners.add(cb);
      }),
      removeEventListener: vi.fn((type: string, cb: MediaListener) => {
        if (type === 'change' && query === DARK_MEDIA_QUERY) listeners.delete(cb);
      }),
      dispatchEvent: vi.fn(),
    })),
  });

  return {
    emit(nextDark: boolean) {
      darkMatches = nextDark;
      const event = { matches: nextDark, media: DARK_MEDIA_QUERY } as MediaQueryListEvent;
      for (const listener of [...listeners]) {
        listener(event);
      }
    },
  };
}

function renderProfile() {
  return render(
    <ThemeProvider>
      <SessionProvider>
        <MemoryRouter initialEntries={['/profile']}>
          <ProfilePage />
        </MemoryRouter>
      </SessionProvider>
    </ThemeProvider>,
  );
}

describe('H5 ThemeProvider 与外观设置', () => {
  beforeEach(() => {
    window.localStorage.clear();
    document.documentElement.removeAttribute('data-theme');
    document.documentElement.style.colorScheme = '';
    let meta = document.querySelector('meta[name="theme-color"]');
    if (!meta) {
      meta = document.createElement('meta');
      meta.setAttribute('name', 'theme-color');
      document.head.appendChild(meta);
    }
    meta.setAttribute('content', '#f4f6f8');
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('默认跟随系统深浅色并响应系统主题实时变化', () => {
    const media = createMatchMediaController(true);
    renderProfile();

    expect(document.documentElement.dataset.theme).toBe('dark');
    expect(document.documentElement.style.colorScheme).toBe('dark');
    expect(document.querySelector('meta[name="theme-color"]')?.getAttribute('content')).toBe('#0b1014');
    expect(screen.getByRole('radio', { name: '跟随系统' })).toBeChecked();

    act(() => {
      media.emit(false);
    });
    expect(document.documentElement.dataset.theme).toBe('light');
    expect(document.documentElement.style.colorScheme).toBe('light');
    expect(document.querySelector('meta[name="theme-color"]')?.getAttribute('content')).toBe('#f4f6f8');
  });

  it('「我的」页可切换外观设置、持久化并在重新挂载后保持，支持跨标签页同步', async () => {
    const user = userEvent.setup();
    const media = createMatchMediaController(false);

    const first = renderProfile();
    expect(document.documentElement.dataset.theme).toBe('light');

    await user.click(screen.getByRole('radio', { name: '深色' }));
    expect(window.localStorage.getItem(H5_THEME_KEY)).toBe('dark');
    expect(document.documentElement.dataset.theme).toBe('dark');
    expect(screen.getByRole('radio', { name: '深色' })).toBeChecked();

    // 手动锁定深色后不受系统变更影响
    act(() => {
      media.emit(false);
    });
    expect(document.documentElement.dataset.theme).toBe('dark');

    // 重新挂载保留偏好
    first.unmount();
    renderProfile();
    expect(document.documentElement.dataset.theme).toBe('dark');
    expect(screen.getByRole('radio', { name: '深色' })).toBeChecked();

    // 跨标签页同步切换回跟随系统
    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: H5_THEME_KEY,
          newValue: 'system',
        }),
      );
    });
    expect(document.documentElement.dataset.theme).toBe('light');
    expect(screen.getByRole('radio', { name: '跟随系统' })).toBeChecked();
  });

  it('PowerCurve Canvas 在主题切换时使用对应配色重绘', () => {
    const media = createMatchMediaController(false);
    const strokeStyles: string[] = [];
    const origGetContext = HTMLCanvasElement.prototype.getContext;
    const mockCtx = {
      clearRect: vi.fn(),
      beginPath: vi.fn(),
      moveTo: vi.fn(),
      lineTo: vi.fn(),
      closePath: vi.fn(),
      stroke: vi.fn(() => {
        strokeStyles.push(mockCtx.strokeStyle);
      }),
      arc: vi.fn(),
      fill: vi.fn(),
      fillText: vi.fn(),
      createLinearGradient: vi.fn(() => ({ addColorStop: vi.fn() })),
      font: '',
      strokeStyle: '',
      fillStyle: '',
      lineWidth: 1,
    };
    HTMLCanvasElement.prototype.getContext = (() => mockCtx) as unknown as typeof origGetContext;

    try {
      const series = [
        { ts: '2026-12-12T05:00:00Z', power_w: 120 },
        { ts: '2026-12-12T05:01:00Z', power_w: 180 },
      ];
      render(
        <ThemeProvider>
          <PowerCurve series={series} />
        </ThemeProvider>,
      );
      expect(strokeStyles).toContain('#E6ECEF');
      expect(strokeStyles).toContain('#00B884');

      strokeStyles.length = 0;
      act(() => {
        media.emit(true);
      });
      expect(strokeStyles).toContain('#26323d');
      expect(strokeStyles).toContain('#34d399');
    } finally {
      HTMLCanvasElement.prototype.getContext = origGetContext;
    }
  });
});
