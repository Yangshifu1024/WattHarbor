import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { session } from '../api/session';
import { PageHeader } from '../components/Header';

const RADII = [1, 5, 10, 20, 50];

export function NearbyStationsPage() {
  const navigate = useNavigate();
  const [items, setItems] = useState<any[]>([]);
  const [latitude, setLatitude] = useState<number | null>(null);
  const [longitude, setLongitude] = useState<number | null>(null);
  const [radiusIndex, setRadiusIndex] = useState(1);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [locationNotice, setLocationNotice] = useState('');
  const [coordinatesOpen, setCoordinatesOpen] = useState(false);
  const [latitudeInput, setLatitudeInput] = useState('');
  const [longitudeInput, setLongitudeInput] = useState('');

  const generationRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  const load = useCallback(async (lat: number | null, lng: number | null, rIdx: number) => {
    const generation = ++generationRef.current;
    setLoading(true);
    setError('');
    setItems([]);
    try {
      const query =
        lat == null || lng == null ? {} : { latitude: lat, longitude: lng, radius_km: RADII[rIdx] };
      const result = await session.request('GET', '/user/station/nearby', query, false);
      if (!mountedRef.current || generation !== generationRef.current) return;
      setItems(
        (result.items || []).map((s: any) => ({
          ...s,
          id: s.id_text ?? s.id,
          distanceText: typeof s.distance_km === 'number' ? `${s.distance_km.toFixed(2)} 公里` : '距离未知',
        })),
      );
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
    const generation = ++generationRef.current;
    setError('');
    setLocationNotice('');
    setLoading(true);
    if (!navigator?.geolocation) {
      setLatitude(null);
      setLongitude(null);
      setLocationNotice('未开启定位，以下按最新电站展示。');
      load(null, null, radiusIndex);
      return;
    }
    navigator.geolocation.getCurrentPosition(
      (pos) => {
        if (!mountedRef.current || generation !== generationRef.current) return;
        const lat = pos.coords.latitude;
        const lng = pos.coords.longitude;
        setLatitude(lat);
        setLongitude(lng);
        load(lat, lng, radiusIndex);
      },
      () => {
        if (!mountedRef.current || generation !== generationRef.current) return;
        setLatitude(null);
        setLongitude(null);
        setLocationNotice('未开启定位，以下按最新电站展示。');
        load(null, null, radiusIndex);
      },
      { timeout: 5000 },
    );
  }, [load, radiusIndex]);

  useEffect(() => {
    locate();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  function useCoordinates() {
    const lat = Number(latitudeInput);
    const lng = Number(longitudeInput);
    if (
      !latitudeInput ||
      !longitudeInput ||
      !Number.isFinite(lat) ||
      Math.abs(lat) > 90 ||
      !Number.isFinite(lng) ||
      Math.abs(lng) > 180
    ) {
      setError('请输入有效经纬度');
      return;
    }
    setLatitude(lat);
    setLongitude(lng);
    setLocationNotice('');
    load(lat, lng, radiusIndex);
  }

  return (
    <div className="container">
      <PageHeader title="附近电站" />
      <button type="button" onClick={locate} disabled={loading}>
        获取当前位置
      </button>
      {locationNotice && <div className="card text-secondary">{locationNotice}</div>}
      {locationNotice && (
        <button type="button" onClick={() => setCoordinatesOpen(!coordinatesOpen)}>
          {coordinatesOpen ? '收起坐标输入' : '定位不可用？手动输入坐标'}
        </button>
      )}
      {locationNotice && coordinatesOpen && (
        <div className="card">
          <div>浏览器定位不可用时，可按站点坐标搜索</div>
          <input
            placeholder="经度，例如 116.397"
            value={longitudeInput}
            onChange={(e) => setLongitudeInput(e.target.value)}
          />
          <input
            placeholder="纬度，例如 39.908"
            value={latitudeInput}
            onChange={(e) => setLatitudeInput(e.target.value)}
          />
          <button type="button" onClick={useCoordinates} disabled={loading}>
            按坐标查询
          </button>
        </div>
      )}
      <div className="card">
        <label>
          搜索半径：
          <select
            aria-label="搜索半径"
            value={radiusIndex}
            onChange={(e) => {
              const next = Number(e.target.value);
              setRadiusIndex(next);
              load(latitude, longitude, next);
            }}
          >
            {RADII.map((r, idx) => (
              <option key={r} value={idx}>
                {r} 公里
              </option>
            ))}
          </select>
        </label>
      </div>
      {error && (
        <div className="card">
          {error}
          <button type="button" onClick={() => load(latitude, longitude, radiusIndex)} disabled={loading}>
            重试
          </button>
        </div>
      )}
      {loading && <div className="card">正在查询…</div>}
      {items.map((item, index) => (
        <div
          className="card"
          key={String(item?.id ?? index)}
          role="button"
          tabIndex={0}
          onClick={() => navigate(`/stations/${encodeURIComponent(String(item.id))}`)}
          onKeyDown={(e) => {
            if (e.key === 'Enter') navigate(`/stations/${encodeURIComponent(String(item.id))}`);
          }}
        >
          <div className="row">
            <div>
              {item?.name} · {item?.distanceText}
            </div>
            <div className="text-secondary">查看设备 ›</div>
          </div>
          <div className="text-secondary">{item?.address || '地址未填写'}</div>
        </div>
      ))}
      {!loading && !error && !items.length && (
        <div className="card">暂无可显示的电站，可重新定位或扩大搜索范围。</div>
      )}
    </div>
  );
}
