import {
  AlertOutlined,
  DownOutlined,
  EnvironmentOutlined,
  ReloadOutlined,
  RightOutlined,
  SafetyCertificateOutlined,
  ShoppingCartOutlined,
  TeamOutlined,
  ThunderboltOutlined,
  ToolOutlined,
  UpOutlined,
  UserAddOutlined,
  UserOutlined,
} from '@ant-design/icons';
import { Button, Segmented, Skeleton, Tag, Typography, theme } from 'antd';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { apiGet } from '../../api/client';
import { isAbortError } from '../../api/errorMessage';
import { LoadError } from '../../components/LoadError';
import { useAdminSession } from '../../context/AdminSessionContext';
import { useMobileBadgesContext } from '../layout/useMobileBadges';

interface TrendDay {
  day: string;
  completed_orders: number;
  settled_cents: number;
}

interface DashboardMetrics {
  charging_orders: number;
  today_orders: number;
  today_settled_cents: number;
  total_users: number;
  new_users: number;
  today_charging_users: number;
  station_count: number;
  device_count: number;
  active_alerts: number;
  insurance?: {
    insured_orders_count: number;
    premium_income_cents: number;
  };
  daily_trend: TrendDay[];
  updated_at: string;
}

interface TodoShortcut {
  key: string;
  label: string;
  count: number;
  path: string;
  permission: string | readonly string[];
}

function MobileTrendChart({ days, kind }: { days: TrendDay[]; kind: 'orders' | 'amount' }) {
  const { token } = theme.useToken();
  const [selectedDay, setSelectedDay] = useState<string>(days[days.length - 1]?.day || '');
  const isAmount = kind === 'amount';
  const valueOf = (day: TrendDay) => (isAmount ? day.settled_cents : day.completed_orders);
  const format = (val: number) => (isAmount ? (val / 100).toFixed(2) : String(val));
  const peak = Math.max(0, ...days.map(valueOf));
  const step = isAmount ? Math.max(25, Math.ceil(peak / 100) * 25) : Math.max(1, Math.ceil(peak / 4));
  const maximum = step * 4;
  const left = 48;
  const top = 20;
  const bottom = 158;
  const width = 300;
  const slot = width / Math.max(1, days.length);
  const barWidth = Math.min(24, slot * 0.56);
  const color = isAmount ? token.colorSuccess : token.colorPrimary;

  const activeDay = days.find((d) => d.day === selectedDay) || days[days.length - 1];

  return (
    <div>
      {activeDay && (
        <div
          style={{
            display: 'flex',
            justifyContent: 'space-between',
            alignItems: 'center',
            padding: '6px 10px',
            borderRadius: 8,
            background: 'var(--admin-surface-subtle)',
            marginBottom: 8,
            fontSize: 12,
          }}
          className="wh-mob-tabular"
        >
          <Typography.Text type="secondary">{activeDay.day}</Typography.Text>
          <Typography.Text strong>
            {isAmount ? `结算 ¥${format(valueOf(activeDay))}` : `完成 ${format(valueOf(activeDay))} 单`}
          </Typography.Text>
        </div>
      )}
      <svg
        viewBox="0 0 364 190"
        style={{ width: '100%', height: 'auto', display: 'block' }}
        role="img"
        aria-label={isAmount ? '近7天结算金额趋势' : '近7天完成订单趋势'}
      >
        {[0, 1, 2, 3, 4].map((idx) => {
          const y = bottom - (idx / 4) * (bottom - top);
          return (
            <g key={idx}>
              <line x1={left} x2={left + width} y1={y} y2={y} stroke={token.colorBorderSecondary} />
              <text x={left - 6} y={y + 4} textAnchor="end" fill={token.colorTextSecondary} fontSize={10}>
                {format(step * idx)}
              </text>
            </g>
          );
        })}
        {days.map((day, idx) => {
          const value = valueOf(day);
          const height = Math.max(2, (value / maximum) * (bottom - top));
          const x = left + slot * (idx + 0.5);
          const isSelected = activeDay?.day === day.day;
          return (
            <g
              key={day.day}
              style={{ cursor: 'pointer' }}
              onClick={() => setSelectedDay(day.day)}
            >
              <rect
                x={x - barWidth / 2}
                y={bottom - height}
                width={barWidth}
                height={height}
                fill={color}
                opacity={isSelected ? 1 : 0.72}
                rx={4}
              />
              <text x={x} y={bottom + 16} textAnchor="middle" fill={token.colorTextSecondary} fontSize={10}>
                {day.day.slice(5)}
              </text>
            </g>
          );
        })}
      </svg>
    </div>
  );
}

/**
 * 移动端角色化工作台：
 * 1. 实时运行 Hero 主卡（点击直达充电中订单）
 * 2. 角色优先待办条（复用 MobileBadgesContext 零后端聚合结果）
 * 3. 紧凑 2 列经营 KPI（默认展示核心 4 项，可展开其余指标）
 * 4. 单图分段切换的近 7 天趋势
 */
export default function MobileDashboard() {
  const navigate = useNavigate();
  const { profile, hasPermission } = useAdminSession();
  const { badges, refresh: refreshBadges } = useMobileBadgesContext();
  const [metrics, setMetrics] = useState<DashboardMetrics | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [kpiExpanded, setKpiExpanded] = useState(false);
  const [trendKind, setTrendKind] = useState<'orders' | 'amount'>('orders');

  const generationRef = useRef(0);
  const controllerRef = useRef<AbortController | null>(null);

  const load = useCallback(async () => {
    controllerRef.current?.abort();
    const controller = new AbortController();
    controllerRef.current = controller;
    const current = ++generationRef.current;
    setLoading(true);
    setError('');
    try {
      const next = await apiGet<DashboardMetrics>('/api/v1/admin/dashboard', undefined, controller.signal);
      if (current !== generationRef.current || controller.signal.aborted) return;
      setMetrics(next);
    } catch (failure: unknown) {
      if (isAbortError(failure) || current !== generationRef.current || controller.signal.aborted) return;
      setError(failure instanceof Error ? failure.message : '仪表盘数据读取失败');
    } finally {
      if (current === generationRef.current && !controller.signal.aborted) setLoading(false);
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    controllerRef.current = controller;
    const current = ++generationRef.current;
    void apiGet<DashboardMetrics>('/api/v1/admin/dashboard', undefined, controller.signal)
      .then((next) => {
        if (current !== generationRef.current || controller.signal.aborted) return;
        setMetrics(next);
        setError('');
        setLoading(false);
      })
      .catch((failure: unknown) => {
        if (isAbortError(failure) || current !== generationRef.current || controller.signal.aborted) return;
        setError(failure instanceof Error ? failure.message : '仪表盘数据读取失败');
        setLoading(false);
      });
    return () => {
      generationRef.current += 1;
      controller.abort();
    };
  }, []);

  const todos = useMemo<TodoShortcut[]>(() => {
    const all: TodoShortcut[] = [
      { key: 'alerts', label: '待确认告警', count: badges.alerts, path: '/alerts?status=active', permission: 'alert.read' },
      { key: 'faults', label: '待派单报修', count: badges.faults, path: '/casework', permission: 'fault.read' },
      { key: 'feedback', label: '待回复反馈', count: badges.feedback, path: '/casework', permission: 'feedback.read' },
      {
        key: 'billing',
        label: '财务待审核',
        count: badges.billing,
        path: '/billing',
        permission: ['finance.read', 'finance.wallet_risk.review', 'finance.refund.read'],
      },
    ];
    const orderByRole: Record<string, readonly string[]> = {
      customer_ops: ['alerts', 'faults', 'feedback', 'billing'],
      customer_cs: ['feedback', 'faults', 'alerts', 'billing'],
      customer_finance: ['billing', 'alerts', 'feedback', 'faults'],
      customer_admin: ['alerts', 'billing', 'faults', 'feedback'],
    };
    const priority = (profile?.role && orderByRole[profile.role]) || orderByRole.customer_admin;
    return all
      .filter((item) => item.count > 0 && hasPermission(item.permission))
      .sort((a, b) => priority.indexOf(a.key) - priority.indexOf(b.key));
  }, [badges.billing, badges.faults, badges.feedback, badges.alerts, hasPermission, profile?.role]);

  const canOrders = hasPermission('order.read');
  const canAlerts = hasPermission('alert.read');
  const trend = metrics?.daily_trend || [];
  const updated = metrics?.updated_at ? new Date(metrics.updated_at).toLocaleTimeString() : '';

  const primaryKpis = [
    { key: 'today_orders', label: '本日订单', value: metrics ? `${metrics.today_orders} 单` : '—', icon: <ShoppingCartOutlined /> },
    { key: 'total_users', label: '总用户数', value: metrics ? `${metrics.total_users} 人` : '—', icon: <TeamOutlined /> },
    { key: 'stations', label: '站点数 / 设备', value: metrics ? `${metrics.station_count} 站 / ${metrics.device_count} 台` : '—', icon: <EnvironmentOutlined /> },
    { key: 'alerts', label: '未恢复告警', value: metrics ? `${metrics.active_alerts} 条` : '—', icon: <AlertOutlined />, path: canAlerts ? '/alerts?status=all' : undefined },
  ];

  const extraKpis = [
    { key: 'new_users', label: '新用户数', value: metrics ? `${metrics.new_users} 人` : '—', icon: <UserAddOutlined /> },
    { key: 'today_users', label: '本日充电用户', value: metrics ? `${metrics.today_charging_users} 人` : '—', icon: <UserOutlined /> },
    { key: 'devices', label: '接入设备数', value: metrics ? `${metrics.device_count} 台` : '—', icon: <ToolOutlined /> },
    {
      key: 'insurance',
      label: '净生效保费（投保单）',
      value: metrics?.insurance
        ? `¥${(metrics.insurance.premium_income_cents / 100).toFixed(2)}（${metrics.insurance.insured_orders_count}单）`
        : '—',
      icon: <SafetyCertificateOutlined />,
    },
  ];

  return (
    <div>
      <div className="wh-mob-list-meta">
        <span className="wh-mob-tabular">{updated ? `更新于 ${updated}` : '实时运行概览'}</span>
        <Button
          type="text"
          size="small"
          icon={<ReloadOutlined />}
          loading={loading}
          onClick={() => {
            void load();
            refreshBadges(true);
          }}
        >
          刷新
        </Button>
      </div>

      {error && (
        <div style={{ marginBottom: 10 }}>
          <LoadError title="仪表盘读取失败" detail={error} onRetry={() => void load()} />
        </div>
      )}

      {loading && !metrics ? (
        <div className="wh-mob-card">
          <Skeleton active paragraph={{ rows: 5 }} />
        </div>
      ) : (
        <>
          {/* 1. 实时运行 Hero 主卡 */}
          <div
            className="wh-mob-hero"
            role={canOrders ? 'button' : undefined}
            tabIndex={canOrders ? 0 : undefined}
            aria-label="当前充电中订单与今日结算额"
            onClick={() => {
              if (canOrders) navigate('/orders?business_status=charging');
            }}
            onKeyDown={(e) => {
              if (canOrders && (e.key === 'Enter' || e.key === ' ')) {
                navigate('/orders?business_status=charging');
              }
            }}
          >
            <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', opacity: 0.9, fontSize: 12 }}>
              <span>
                <ThunderboltOutlined /> 实时充电中订单
              </span>
              {canOrders && (
                <span>
                  查看列表 <RightOutlined style={{ fontSize: 10 }} />
                </span>
              )}
            </div>
            <div style={{ display: 'flex', alignItems: 'baseline', justifyContent: 'space-between', marginTop: 8 }} className="wh-mob-tabular">
              <div>
                <span style={{ fontSize: 32, fontWeight: 700, lineHeight: 1.1 }}>
                  {metrics ? metrics.charging_orders : '—'}
                </span>
                <span style={{ marginLeft: 4, fontSize: 13, opacity: 0.9 }}>单在充</span>
              </div>
              <div style={{ textAlign: 'right' }}>
                <div style={{ fontSize: 11, opacity: 0.85 }}>今日结算金额</div>
                <div style={{ fontSize: 20, fontWeight: 600 }}>
                  ¥{metrics ? (metrics.today_settled_cents / 100).toFixed(2) : '—'}
                </div>
              </div>
            </div>
          </div>

          {/* 2. 角色优先待办条（仅存在待办时渲染） */}
          {todos.length > 0 && (
            <section aria-label="角色待办队列" className="wh-mob-todo-strip">
              {todos.map((item) => (
                <button
                  key={item.key}
                  type="button"
                  className="wh-mob-todo-chip"
                  onClick={() => navigate(item.path)}
                >
                  <div>
                    <div style={{ fontSize: 12, color: 'var(--admin-text-secondary)' }}>{item.label}</div>
                    <div style={{ fontSize: 18, fontWeight: 700, color: 'var(--admin-error)' }} className="wh-mob-tabular">
                      {item.count}
                    </div>
                  </div>
                  <Tag color="red" style={{ marginInlineEnd: 0 }}>去处理</Tag>
                </button>
              ))}
            </section>
          )}

          {/* 3. 紧凑 2 列 KPI */}
          <section className="wh-mob-card" style={{ marginBottom: 10 }}>
            <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 8 }}>
              <Typography.Text strong style={{ fontSize: 14 }}>核心经营指标</Typography.Text>
              <Button
                type="link"
                size="small"
                icon={kpiExpanded ? <UpOutlined /> : <DownOutlined />}
                onClick={() => setKpiExpanded((prev) => !prev)}
              >
                {kpiExpanded ? '收起' : '展开全部'}
              </Button>
            </div>
            <div className="wh-mob-kpi-grid">
              {[...primaryKpis, ...(kpiExpanded ? extraKpis : [])].map((item) => {
                const targetPath = 'path' in item ? item.path : undefined;
                return (
                  <div
                    key={item.key}
                    className="wh-mob-kpi-box"
                    style={targetPath ? { cursor: 'pointer' } : undefined}
                    onClick={targetPath ? () => navigate(targetPath) : undefined}
                  >
                    <div style={{ fontSize: 11, color: 'var(--admin-text-tertiary)', display: 'flex', alignItems: 'center', gap: 4 }}>
                      {item.icon}
                      <span>{item.label}</span>
                    </div>
                    <div style={{ marginTop: 4, fontSize: 15, fontWeight: 600 }} className="wh-mob-tabular">
                      {item.value}
                    </div>
                  </div>
                );
              })}
            </div>
          </section>

          {/* 4. 单图分段切换近 7 天趋势 */}
          <section className="wh-mob-card">
            <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8, marginBottom: 10 }}>
              <Typography.Text strong style={{ fontSize: 14 }}>近 7 天趋势</Typography.Text>
              <Segmented<'orders' | 'amount'>
                size="small"
                value={trendKind}
                onChange={(val) => setTrendKind(val)}
                options={[
                  { label: '完成订单', value: 'orders' },
                  { label: '结算金额', value: 'amount' },
                ]}
              />
            </div>
            {trend.length > 0 ? (
              <MobileTrendChart days={trend} kind={trendKind} />
            ) : (
              <Typography.Text type="secondary">暂无趋势数据</Typography.Text>
            )}
          </section>
        </>
      )}
    </div>
  );
}
