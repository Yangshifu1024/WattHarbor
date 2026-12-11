import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { session } from '../api/session';
import { PageHeader } from '../components/Header';
import cover from '../assets/station-cover.jpg';

const RADII = [1, 5, 10];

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

export function NearbyStationsPage() {
  const navigate = useNavigate();
  const [items, setItems] = useState<any[]>([]);
  const [latitude, setLatitude] = useState<number | null>(null);
  const [longitude, setLongitude] = useState<number | null>(null);
  const [radiusIndex, setRadiusIndex] = useState(1);
  const [page, setPage] = useState(1);
  const [hasMore, setHasMore] = useState(false);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [locationNotice, setLocationNotice] = useState('');

  const locationGeneration = useRef(0);
  const radiusRef = useRef(radiusIndex);
  const generationRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
      locationGeneration.current++;
    };
  }, []);

  const load = useCallback(async (lat: number | null, lng: number | null, rIdx: number, targetPage = 1) => {
    const generation = ++generationRef.current;
    setLoading(true);
    setError('');
    if (targetPage === 1) {
      setItems([]);
      setPage(1);
      setHasMore(false);
    }
    try {
      const query =
        lat == null || lng == null ? {} : { latitude: lat, longitude: lng, radius_km: RADII[rIdx] };
      const result = await session.request('GET', '/user/station/nearby', targetPage === 1 ? query : { ...query, page: targetPage }, false);
      if (!mountedRef.current || generation !== generationRef.current) return;
      const next = (result.items || []).map((s: any) => {
          const id = s.id_text ?? s.id;
          return {
            ...s,
            id,
            coverIndex: Number(String(id).slice(-1)) % 3,
            distanceText: typeof s.distance_km === 'number' ? `${s.distance_km.toFixed(2)} km` : '距离未知',
          };
        });
      setItems((current) => targetPage === 1 ? next : current.concat(next));
      setPage(targetPage);
      setHasMore(result.has_more === true);
    } catch (e) {
      if (mountedRef.current && generation === generationRef.current) {
        setError((e as Error).message || '站点查询失败');
      }
    } finally {
      if (mountedRef.current && generation === generationRef.current) {
        setLoading(false);
      }
    }
  }, []);

  const locate = useCallback(() => {
    const generation = ++locationGeneration.current;
    generationRef.current++;
    setError('');
    setLocationNotice('');
    setLoading(true);
    if (!navigator?.geolocation) {
      setLatitude(null);
      setLongitude(null);
      setLocationNotice('未开启定位，以下按最新电站展示。');
      load(null, null, radiusRef.current);
      return;
    }
    navigator.geolocation.getCurrentPosition(
      (pos) => {
        if (!mountedRef.current || generation !== locationGeneration.current) return;
        const lat = pos.coords.latitude;
        const lng = pos.coords.longitude;
        setLatitude(lat);
        setLongitude(lng);
        load(lat, lng, radiusRef.current);
      },
      () => {
        if (!mountedRef.current || generation !== locationGeneration.current) return;
        setLatitude(null);
        setLongitude(null);
        setLocationNotice('未开启定位，以下按最新电站展示。');
        load(null, null, radiusRef.current);
      },
      { timeout: 5000 },
    );
  }, [load]);

  useEffect(() => {
    locate();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const located = latitude != null && longitude != null;

  return (
    <div className="container account-page">
      <PageHeader
        title="附近电站"
        action={
          <button type="button" className="header-pill-btn" onClick={locate} disabled={loading}>
            重新定位
          </button>
        }
      />

      <div className="card nearby-control-card">
        <div className="nearby-loc-row">
          <div className="nearby-loc-status">
            <span className={`loc-dot${located ? '' : ' muted-dot'}`} />
            <span>
              {located
                ? '已获取当前位置'
                : locationNotice || '正在获取当前位置…'}
            </span>
          </div>
        </div>

        <div className="nearby-radius-label">搜索半径</div>
        <div className="filter-tabs" role="radiogroup" aria-label="搜索半径">
          {RADII.map((r, idx) => (
            <button
              type="button"
              key={r}
              role="radio"
              disabled={!located && !!locationNotice}
              aria-checked={radiusIndex === idx}
              className={`filter-tab${radiusIndex === idx ? ' current' : ''}`}
              onClick={() => {
                radiusRef.current = idx;
                setRadiusIndex(idx);
                if (located) load(latitude, longitude, idx);
              }}
            >
              {r} km
            </button>
          ))}
        </div>
      </div>

      {error && (
        <div className="card error">
          <div>{error}</div>
          <button type="button" className="account-action" onClick={() => load(latitude, longitude, radiusIndex)} disabled={loading}>
            重试
          </button>
        </div>
      )}

      {loading && <div className="card text-secondary">正在查询附近电站…</div>}

      {!loading && !error && (
        <div className="nearby-list-meta">
          <span>已显示 {items.length} 座站点</span>
          <span>{located ? '按距离升序' : '按最新排序'}</span>
        </div>
      )}

      {items.map((item, index) => {
        const meter = stationMeter(item);
        return (
          <button
            type="button"
            className="station-card-btn"
            key={String(item?.id ?? index)}
            onClick={() => navigate(`/stations/${encodeURIComponent(String(item.id))}`)}
          >
            <div className="station-card-top">
              <div className="station-cover">
                <img className={`cover-strip cover-${item.coverIndex}`} src={cover} alt="" />
              </div>
              <div className="entry-copy">
                <div className="station-title-row">
                  <span className="entry-title">{item?.name || '未命名电站'}</span>
                  <span className="station-dist-pill">{item?.distanceText}</span>
                </div>
                <span className="muted">{item?.address || '地址未填写'}</span>
              </div>
              <span className="chevron">›</span>
            </div>
            {meter ? (
              <div className="station-meter">
                <div className="meter-head">
                  <span className="meter-label">实时可用端口</span>
                  <span className={`meter-status ${meter.tone}`}>
                    {item.available_port_count} / {item.total_port_count} 空闲 · {meter.label}
                  </span>
                </div>
                <div className="meter-track">
                  <div className={`meter-fill ${meter.tone}`} style={{ width: `${meter.pct}%` }} />
                </div>
              </div>
            ) : (
              <div className="station-meter">
                <div className="meter-head" style={{ marginBottom: 0 }}>
                  <span className="meter-label">
                    {typeof item?.available_port_count === 'number'
                      ? `空闲端口 ${item.available_port_count} 个`
                      : '查看设备与端口状态'}
                  </span>
                  <span className="meter-status tone-good">查看设备 ›</span>
                </div>
              </div>
            )}
          </button>
        );
      })}

      {hasMore && <button type="button" className="account-action" disabled={loading}
        onClick={() => load(latitude, longitude, radiusIndex, page + 1)}>加载更多</button>}
      {!loading && !error && !items.length && (
        <div className="card text-secondary">暂无可显示的电站，可重新定位或扩大搜索范围。</div>
      )}
    </div>
  );
}
