import { useEffect, useRef, useState } from 'react';
import { useNavigate, useSearchParams } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { PageHeader } from '../components/Header';
import { Icon } from '../components/Icon';
import { normalizeCode, resolveFaultDevice } from '../utils/scan';

export function ScanPage() {
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const { developmentLogin } = useSession();
  const reportFault = searchParams.get('report_fault') === '1';

  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [manualCode, setManualCode] = useState('');
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => { mountedRef.current = false; };
  }, []);

  async function openResult(code: string) {
    const valid = normalizeCode(code);
    if (reportFault) {
      const deviceId = await resolveFaultDevice(session, valid);
      if (!mountedRef.current) return;
      navigate('/fault?device_id=' + encodeURIComponent(deviceId));
      return;
    }
    navigate('/scan-result?code=' + encodeURIComponent(valid));
  }

  async function submitCode(raw: string) {
    if (busy) return;
    setBusy(true);
    setError('');
    try {
      await openResult(raw.trim());
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '设备查询打开失败，请重试');
    } finally {
      if (mountedRef.current) setBusy(false);
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title={reportFault ? '识别报修设备' : '扫码充电'} />
      {reportFault && <div className="page-footnote">扫描设备或插座二维码，识别后进入设备报修</div>}
      <div className="scan-hero-card">
        <div className="scan-viewfinder">
          <Icon name="lightning-bolt" size={34} />
        </div>
        <div className="heading" style={{ color: '#fff', marginBottom: 4 }}>请扫描充电设备或端口上的二维码</div>
        <div className="text-secondary">当前浏览器请粘贴二维码内容，或输入设备编号 / 插座码。</div>
      </div>
      <div className="card">
        <div>也可以输入设备编号或端口码</div>
        <input
          aria-label="设备编号或端口码"
          placeholder="请输入设备编号或端口码"
          maxLength={64}
          value={manualCode}
          onChange={(e) => setManualCode(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === 'Enter' && manualCode) submitCode(manualCode);
          }}
        />
        <button
          type="button"
          data-variant="primary"
          onClick={() => submitCode(manualCode)}
          disabled={busy || !manualCode}
        >
          查询
        </button>
      </div>
      {developmentLogin && (
        <div className="card">
          <div>双模拟器快捷入口（先在后台创建对应设备）</div>
          {['5348240514082652', '5348240514082653'].map((id, i) => (
            <button
              type="button"
              key={id}
              onClick={() => {
                setManualCode(id);
                submitCode(id);
              }}
              disabled={busy}
            >
              模拟器 {i + 1} · {id}
            </button>
          ))}
        </div>
      )}
      {error && <div className="card">{error}</div>}
    </div>
  );
}
