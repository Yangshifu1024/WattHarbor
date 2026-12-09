import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate, useParams, useSearchParams } from 'react-router-dom';
import { session } from '../api/session';
import { ChargingBanner } from '../components/ChargingBanner';
import { MobileHeader, Notice } from '../components/Header';
import { TabBar } from '../components/TabBar';

function formatTime(value: string) {
  const at = new Date(value);
  if (Number.isNaN(at.getTime())) return '时间未知';
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${at.getFullYear()}-${pad(at.getMonth() + 1)}-${pad(at.getDate())} ${pad(at.getHours())}:${pad(at.getMinutes())}`;
}

function deviceView(device: any, index: number) {
  const online = device?.online === true;
  const known = device?.runtime_available !== false;
  return {
    device_id: device?.device_id || '',
    online,
    number: String(index + 1).padStart(2, '0'),
    available: device.available_port_count ?? null,
    total: device.total_port_count ?? null,
    statusText: online ? '在线' : known ? '离线' : '状态未知',
    lastHeartbeatText: device?.last_heartbeat_at ? formatTime(device.last_heartbeat_at) : '从未上报',
    clickable: online && (!device.status || device.status === 'enabled'),
  };
}

export function StationDetailPage() {
  const navigate = useNavigate();
  const params = useParams<{ id: string }>();
  const [searchParams] = useSearchParams();
  const stationId = params.id || searchParams.get('id') || '';

  const [station, setStation] = useState<any>(null);
  const [announcements, setAnnouncements] = useState<any[]>([]);
  const [devices, setDevices] = useState<any[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');

  const generationRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  const load = useCallback(async () => {
    if (!stationId) {
      setError('缺少站点标识');
      return;
    }
    const generation = ++generationRef.current;
    setLoading(true);
    setError('');
    setStation(null);
    try {
      const data = await session.request('GET', '/user/station/' + encodeURIComponent(stationId), undefined, false);
      if (!mountedRef.current || generation !== generationRef.current) return;
      setStation(data);
      setAnnouncements(data?.announcements || []);
      setDevices((data?.devices || []).map(deviceView));
    } catch (e) {
      if (mountedRef.current && generation === generationRef.current) {
        setError((e as Error).message || '站点查询失败');
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current) {
        setLoading(false);
      }
    }
  }, [stationId]);

  useEffect(() => {
    load();
  }, [load]);

  function openDevice(d: any) {
    if (!d.clickable) return;
    navigate(
      `/scan-result?code=${encodeURIComponent(d.device_id)}&station=${encodeURIComponent(station?.name || '')}&number=${d.number}`,
    );
  }

  return (
    <div className="mobile-shell">
      <div className="mobile-page station-page">
        <MobileHeader parent="首页" />
        <ChargingBanner compact />
        {loading && <Notice>正在读取电站…</Notice>}
        {error && (
          <Notice tone="error" retry={load} busy={loading}>
            {error}
          </Notice>
        )}
        {station && (
          <>
            <div className="station-info-card">
              <div className="section-title">{station.name || '未命名电站'}</div>
              <span className="muted">{station.address || '地址未填写'}</span>
            </div>
            <div className="section-line spaced">
              <span className="section-subtitle">设备列表</span>
              <span className="muted">{devices.length} 台设备</span>
            </div>
            {devices.map((d) => {
              const hasMeter = typeof d.available === 'number' && typeof d.total === 'number' && d.total > 0;
              const pct = hasMeter ? Math.max(0, Math.min(100, Math.round((d.available / d.total) * 100))) : 0;
              return (
                <button
                  type="button"
                  className="list-entry station-card"
                  key={d.device_id}
                  disabled={!d.clickable}
                  onClick={() => openDevice(d)}
                >
                  <div className="station-card-top">
                    <div className="device-symbol">
                      <div />
                    </div>
                    <div className="entry-copy">
                      <span className="entry-title">
                        {d.number} 号设备
                        <span className={`device-badge ${d.online ? 'online' : 'offline'}`}>{d.statusText}</span>
                      </span>
                      <span className="muted serial">{d.device_id}</span>
                    </div>
                    <div className="entry-numbers">
                      <span>
                        {d.available ?? '—'} / {d.total ?? '—'}
                      </span>
                      <span className="muted">{d.clickable ? '空闲 / 总端口' : d.online ? '暂停服务' : d.statusText}</span>
                    </div>
                    <span className="chevron">›</span>
                  </div>
                  {hasMeter && (
                    <div className="station-meter">
                      <div className="meter-track">
                        <div
                          className={`meter-fill ${d.online && d.available > 0 ? 'tone-good' : 'tone-full'}`}
                          style={{ width: `${pct}%` }}
                        />
                      </div>
                    </div>
                  )}
                </button>
              );
            })}
            {!devices.length && <Notice>该站点暂无设备记录</Notice>}
            {announcements.map((item, i) => (
              <div className="card station-notice-card" key={item.id ?? i}>
                <span className="entry-title">{item.title || '站内公告'}</span>
                <span className="muted">{item.content}</span>
              </div>
            ))}
          </>
        )}
      </div>
      <TabBar active="home" />
    </div>
  );
}
