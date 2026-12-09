import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { ChargingBanner } from '../components/ChargingBanner';
import { MobileHeader, Notice } from '../components/Header';
import { Icon } from '../components/Icon';
import { TabBar } from '../components/TabBar';
import cover from '../assets/station-cover.jpg';

const ONGOING_LABELS: Record<string, string> = {
  pending_start: '已支付，设备启动确认中',
  charging: '正在充电',
};

function stationMeter(station: any) {
  const avail = station.available_port_count;
  const total = station.total_port_count;
  if (typeof avail !== 'number' || typeof total !== 'number' || total <= 0) {
    return null;
  }
  const pct = Math.max(0, Math.min(100, Math.round((avail / total) * 100)));
  if (avail === 0) return { pct, tone: 'tone-full', label: '已满' };
  if (avail / total <= 0.2) return { pct, tone: 'tone-warn', label: '紧张' };
  return { pct, tone: 'tone-good', label: '充裕' };
}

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

  const showSafety = !stationError && !stationLoading && stations.length > 0 && stations.length <= 2 && !moreStations;

  return (
    <div className="mobile-shell">
      <div className="mobile-page home-page">
        <MobileHeader
          right={
            <button type="button" className="brand-loc-pill" onClick={() => navigate('/stations/nearby')}>
              <span className="brand-loc-icon">
                <Icon name="map-pin" size={13} />
              </span>
              <span>附近找桩</span>
            </button>
          }
        />

        {ongoing && (
          <button
            type="button"
            className="ongoing-card"
            onClick={() => navigate(`/charge/charging?order_no=${encodeURIComponent(ongoing.order_no)}`)}
          >
            <div className="ongoing-top">
              <span className="ongoing-pulse">
                <span className="ongoing-dot" />
                <span>进行中订单</span>
              </span>
              <span className="ongoing-tail">查看状态 ›</span>
            </div>
            <div className="ongoing-main">
              <span className="ongoing-title">{ongoing.statusLabel}</span>
            </div>
            <div className="ongoing-sub">
              设备 {ongoing.device_id} · 端口 {ongoing.port_no ?? '—'}
            </div>
            <div className="ongoing-progress">
              <div className="ongoing-progress-bar" />
            </div>
          </button>
        )}

        <ChargingBanner compact={!!ongoing} onScan={() => navigate('/scan')} />

        <div className="home-quick-grid">
          <button type="button" className="home-quick-item" onClick={() => navigate('/wallet')}>
            <div className="quick-icon-wrap tone-green">
              <Icon name="wallet" size={18} />
            </div>
            <span className="quick-title">钱包充值</span>
            <span className="quick-sub">查余额</span>
          </button>
          <button type="button" className="home-quick-item" onClick={() => navigate('/wallet/cards')}>
            <div className="quick-icon-wrap tone-slate">
              <Icon name="credit-card" size={18} />
            </div>
            <span className="quick-title">在线电卡</span>
            <span className="quick-sub">刷卡充</span>
          </button>
          <button type="button" className="home-quick-item" onClick={() => navigate('/coupons/my')}>
            <div className="quick-icon-wrap tone-amber">
              <Icon name="tags" size={18} />
            </div>
            <span className="quick-title">优惠券</span>
            <span className="quick-sub">享减免</span>
          </button>
          <button type="button" className="home-quick-item" onClick={() => navigate('/charge/history')}>
            <div className="quick-icon-wrap tone-slate">
              <Icon name="clock" size={18} />
            </div>
            <span className="quick-title">充电记录</span>
            <span className="quick-sub">查账单</span>
          </button>
        </div>

        {announcements.length > 0 && (
          <button type="button" className="home-notice-bar" onClick={() => navigate('/announcements')}>
            <div className="notice-left">
              <span className="notice-pill">公告</span>
              <span className="notice-text">公告 · {announcements[0].title}</span>
            </div>
            <span className="chevron">›</span>
          </button>
        )}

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

        {stations.map((station) => {
          const meter = stationMeter(station);
          return (
            <button
              type="button"
              key={String(station.id)}
              className="list-entry station-card"
              onClick={() => navigate(`/stations/${encodeURIComponent(String(station.id))}`)}
            >
              <div className="station-card-top">
                <div className="station-cover">
                  <img className={`cover-strip cover-${station.coverIndex}`} src={cover} alt="" />
                </div>
                <div className="entry-copy">
                  <div className="station-title-row">
                    <span className="entry-title">{station.name || '未命名电站'}</span>
                    {typeof station.distance_km === 'number' && (
                      <span className="station-dist-pill">{station.distance_km.toFixed(2)} km</span>
                    )}
                  </div>
                  <span className="muted">{station.address || '地址未填写'}</span>
                </div>
                {!meter && (
                  <div className="entry-numbers">
                    <span>{station.available_port_count ?? '—'}</span>
                    <span className="muted">空闲端口</span>
                  </div>
                )}
                <span className="chevron">›</span>
              </div>
              {meter && (
                <div className="station-meter">
                  <div className="meter-head">
                    <span className="meter-label">实时可用端口</span>
                    <span className={`meter-status ${meter.tone}`}>
                      {station.available_port_count} / {station.total_port_count} 空闲 · {meter.label}
                    </span>
                  </div>
                  <div className="meter-track">
                    <div className={`meter-fill ${meter.tone}`} style={{ width: `${meter.pct}%` }} />
                  </div>
                </div>
              )}
            </button>
          );
        })}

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

        {showSafety && (
          <div className="home-safety-card">
            <div className="safety-head">
              <span>电港安全护航标准</span>
              <span className="safety-tag">DC589 智能监测</span>
            </div>
            <div className="safety-grid">
              <div className="safety-item">
                <span className="safety-title">充满自停</span>
                <span className="safety-desc">防过充护电池</span>
              </div>
              <div className="safety-item">
                <span className="safety-title">实时曲线</span>
                <span className="safety-desc">异常自动断电</span>
              </div>
              <div className="safety-item">
                <span className="safety-title">未充退费</span>
                <span className="safety-desc">余额原路可退</span>
              </div>
            </div>
          </div>
        )}
      </div>
      <TabBar active="home" />
    </div>
  );
}
