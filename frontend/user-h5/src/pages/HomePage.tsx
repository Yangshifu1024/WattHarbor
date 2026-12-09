import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { ChargingBanner } from '../components/ChargingBanner';
import { MobileHeader, Notice } from '../components/Header';
import { TabBar } from '../components/TabBar';
import cover from '../assets/station-cover.jpg';

const ONGOING_LABELS: Record<string, string> = {
  pending_start: '已支付，设备启动确认中',
  charging: '正在充电',
};

export function HomePage() {
  const navigate = useNavigate();
  const { token, generation: sessionGen } = useSession();
  const [ongoing, setOngoing] = useState<any>(null);
  const [announcements, setAnnouncements] = useState<{ id: string | number; title: string }[]>([]);
  const [stations, setStations] = useState<any[]>([]);
  const [page, setPage] = useState(0);
  const [stationLoading, setStationLoading] = useState(false);
  const [moreStations, setMoreStations] = useState(false);
  const [stationError, setStationError] = useState('');

  const listGenerationRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const loadStations = useCallback(async (append = false, nextPage = 1) => {
    const generation = ++listGenerationRef.current;
    const query = { page: nextPage, page_size: 20 };
    setStationLoading(true);
    setStationError('');
    if (!append) {
      setStations([]);
      setPage(0);
      setMoreStations(false);
    }
    try {
      const result = await session.request('GET', '/user/station/nearby', query, false);
      if (!mountedRef.current || generation !== listGenerationRef.current) return;
      const rows = (result.items || []).map((station: any) => {
        const id = station.id_text ?? station.id;
        return { ...station, id, coverIndex: Number(String(id).slice(-1)) % 3 };
      });
      setStations((prev) => {
        const base = append ? prev : [];
        const seen = new Set(base.map((s) => s.id));
        return base.concat(rows.filter((s: any) => !seen.has(s.id)));
      });
      setPage(nextPage);
      setMoreStations(rows.length === query.page_size);
    } catch (error) {
      if (mountedRef.current && generation === listGenerationRef.current) {
        setStationError((error as Error).message || '站点读取失败');
      }
    } finally {
      if (mountedRef.current && generation === listGenerationRef.current) {
        setStationLoading(false);
      }
    }
  }, []);

  useEffect(() => {
    let active = true;
    session
      .request('GET', '/user/announcement/list', undefined, false)
      .then((ann) => {
        if (!active) return;
        setAnnouncements(
          (ann.items || []).slice(0, 3).map((item: any) => ({
            id: item.id,
            title: item.title || '未命名公告',
          })),
        );
      })
      .catch(() => {
        if (active) setAnnouncements([]);
      });

    if (!token) {
      setOngoing(null);
    } else {
      session
        .request('GET', '/user/charge/ongoing')
        .then((ong) => {
          if (!active) return;
          setOngoing(
            ong?.order_no
              ? { ...ong, statusLabel: ONGOING_LABELS[ong.business_status] || '处理中' }
              : null,
          );
        })
        .catch(() => {
          if (active) setOngoing(null);
        });
    }
    return () => {
      active = false;
    };
  }, [token, sessionGen]);

  useEffect(() => {
    loadStations(false, 1);
  }, [loadStations]);

  return (
    <div className="mobile-shell">
      <div className="mobile-page home-page">
        <MobileHeader />
        <ChargingBanner />
        <div className="section-line">
          <div className="section-title-group">
            <span className="section-title">充电站</span>
            <span className="muted">
              {moreStations ? '已加载' : '共'} {stations.length} 个站点
            </span>
          </div>
          <button type="button" className="plain-action" onClick={() => navigate('/stations/nearby')}>
            按定位找桩 ›
          </button>
        </div>
        {stations.map((station) => (
          <button
            type="button"
            key={String(station.id)}
            className="list-entry"
            onClick={() => navigate(`/stations/${encodeURIComponent(String(station.id))}`)}
          >
            <div className="station-cover">
              <img className={`cover-strip cover-${station.coverIndex}`} src={cover} alt="" />
            </div>
            <div className="entry-copy">
              <span className="entry-title">{station.name || '未命名电站'}</span>
              <span className="muted">{station.address || '地址未填写'}</span>
            </div>
            <div className="entry-numbers">
              <span>{station.available_port_count ?? '—'}</span>
              <span className="muted">空闲端口</span>
            </div>
            <span className="chevron">›</span>
          </button>
        ))}
        {stationLoading && (
          <div className="station-loading muted">
            {stations.length ? '正在加载更多站点…' : '正在读取充电站…'}
          </div>
        )}
        {stationError && (
          <Notice tone="error" retry={() => loadStations(page > 0, page > 0 ? page + 1 : 1)}>
            {stationError}
          </Notice>
        )}
        {!stationError && !stationLoading && !stations.length && <Notice>暂无可显示的充电站</Notice>}
        {!stationError && !stationLoading && moreStations && (
          <button type="button" className="plain-action" onClick={() => loadStations(true, page + 1)}>
            加载更多站点
          </button>
        )}
        {ongoing && (
          <button
            type="button"
            className="list-entry"
            onClick={() => navigate(`/charge/charging?order_no=${encodeURIComponent(ongoing.order_no)}`)}
          >
            <div className="entry-copy">
              <span className="entry-title">{ongoing.statusLabel}</span>
              <span className="muted">
                设备 {ongoing.device_id} · 端口 {ongoing.port_no ?? '—'}
              </span>
            </div>
            <span className="entry-tail">查看状态 ›</span>
          </button>
        )}
        {announcements.length > 0 && (
          <button type="button" className="list-entry" onClick={() => navigate('/announcements')}>
            <span>公告 · {announcements[0].title}</span>
            <span>›</span>
          </button>
        )}
      </div>
      <TabBar active="home" />
    </div>
  );
}
