import { useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { normalizeCode } from '../utils/scan';
import { Icon, type IconName } from './Icon';

const tabs: { key: 'home' | 'scan' | 'profile'; label: string; icon: IconName; path: string }[] = [
  { key: 'home', label: '首页', icon: 'home', path: '/' },
  { key: 'scan', label: '扫码', icon: 'camera', path: '/scan' },
  { key: 'profile', label: '我的', icon: 'user', path: '/profile' },
];

/** H5 底部导航：首页 / 扫码输入弹窗 / 我的。 */
export function TabBar({ active, disabled = false }: { active: 'home' | 'profile'; disabled?: boolean }) {
  const navigate = useNavigate();
  const opening = useRef(false);
  const [manual, setManual] = useState(false);
  const [code, setCode] = useState('');
  const [error, setError] = useState('');

  function submitCode() {
    if (opening.current) return;
    opening.current = true;
    try {
      const valid = normalizeCode(code.trim());
      setManual(false);
      navigate('/scan-result?code=' + encodeURIComponent(valid));
    } catch (reason) {
      setError((reason as Error)?.message || '无法打开设备，请检查编号后重试');
    } finally {
      opening.current = false;
    }
  }

  function select(item: (typeof tabs)[number]) {
    if (opening.current || disabled) return;
    if (item.key === 'scan') {
      setCode('');
      setError('');
      setManual(true);
      return;
    }
    navigate(item.path);
  }

  return (
    <>
      {manual && (
        <div className="scan-overlay" role="dialog" aria-modal="true" aria-label="扫码充电">
          <div className="scan-dialog">
            <span className="section-subtitle">扫码充电</span>
            <p className="muted">粘贴二维码内容，或输入桩身设备编号、插座码。</p>
            <input
              autoFocus
              maxLength={2048}
              aria-label="设备编号或插座码"
              placeholder="设备编号或插座码"
              value={code}
              onChange={(e) => setCode(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && code.trim()) submitCode();
              }}
            />
            {error && <span className="error">{error}</span>}
            <button type="button" data-variant="primary" disabled={!code.trim()} onClick={submitCode}>
              查找设备
            </button>
            <button type="button" onClick={() => setManual(false)}>
              取消
            </button>
          </div>
        </div>
      )}
      <div className="tab-bar-spacer" />
      <nav className="tab-bar" aria-label="主导航">
        {tabs.map((item) => (
          <button
            type="button"
            key={item.key}
            disabled={disabled}
            aria-label={item.label + (active === item.key ? '，当前栏目' : '')}
            className={
              'tab-item' +
              (active === item.key ? ' tab-item-active' : '') +
              (item.key === 'scan' ? ' tab-scan' : '')
            }
            onClick={() => select(item)}
          >
            <div className="tab-icon-wrap">
              {item.key === 'scan' ? (
                <div className="scan-frame">
                  <div />
                </div>
              ) : (
                <Icon name={item.icon} size={19} />
              )}
            </div>
            <span className="tab-label">{item.label}</span>
          </button>
        ))}
      </nav>
    </>
  );
}
