import { ReloadOutlined, SafetyOutlined } from '@ant-design/icons';
import { Alert, Button, Collapse, Tag, Typography } from 'antd';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { adminSession, apiGet } from '../../api/client';
import { isAbortError } from '../../api/errorMessage';
import { ADMIN_SESSION_EVENT } from '../../api/session';
import { LoadError } from '../../components/LoadError';
import { useAdminSession } from '../../context/AdminSessionContext';
import type { AdminRole, PermissionItem } from '../../pages/Roles';
import { MobileCard } from '../components/MobileCardList';
import { MobileDetailView } from '../components/MobileDetailView';

const MODULE_LABELS: Record<string, string> = {
  dashboard: '运营仪表盘',
  order: '订单管理',
  station: '站点管理',
  device: '设备与反馈',
  pricing: '计费与模板',
  user: '用户与在线卡',
  coupon: '优惠券与活动',
  announcement: '公告管理',
  finance: '财务与结算',
  refund: '退款与风控',
  billing: '计费复核',
  export: '数据导出',
  vendor: '厂商管理',
  alert: '告警管理',
  fault: '设备报修',
  feedback: '用户反馈',
  admin_user: '后台账号',
  role: '角色权限',
  audit: '审计日志',
};

function extractErrorMessage(cause: unknown, fallback: string): string {
  if (cause instanceof Error && cause.message) return cause.message;
  if (cause && typeof cause === 'object' && 'message' in cause) {
    const text = (cause as { message?: unknown }).message;
    if (typeof text === 'string' && text) return text;
  }
  return fallback;
}

/**
 * 移动端角色权限只读查阅：
 * 角色切换卡片 + 全屏按业务模块折叠的权限清单（Collapse Accordion），替代桌面宽权限矩阵。
 */
export default function MobileRoles() {
  const [roles, setRoles] = useState<AdminRole[]>([]);
  const [permissions, setPermissions] = useState<PermissionItem[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [viewingRole, setViewingRole] = useState<AdminRole | null>(null);
  const sessionEpoch = useRef(adminSession.epoch());
  const generation = useRef(0);
  const controllerRef = useRef<AbortController | null>(null);
  const { profile, permissions: actorPermissions } = useAdminSession();

  const isCurrentRequest = (current: number) =>
    current === generation.current && sessionEpoch.current === adminSession.epoch();

  const groupedPermissions = useMemo(() => {
    const byModule = new Map<string, PermissionItem[]>();
    for (const item of permissions) {
      const list = byModule.get(item.module);
      if (list) list.push(item);
      else byModule.set(item.module, [item]);
    }
    return Array.from(byModule.entries()).map(([module, items]) => ({
      module,
      label: MODULE_LABELS[module] || module,
      items,
    }));
  }, [permissions]);

  const load = useCallback(async () => {
    if (sessionEpoch.current !== adminSession.epoch()) return;
    controllerRef.current?.abort();
    const controller = new AbortController();
    controllerRef.current = controller;
    const current = ++generation.current;
    setLoading(true);
    setError('');
    try {
      const [rolesResult, permissionsResult] = await Promise.all([
        apiGet<{ items: AdminRole[] }>('/api/v1/admin/roles', undefined, controller.signal),
        apiGet<{ items: PermissionItem[] }>('/api/v1/admin/permissions', undefined, controller.signal),
      ]);
      if (!isCurrentRequest(current) || controller.signal.aborted) return;
      setRoles(Array.isArray(rolesResult?.items) ? rolesResult.items : []);
      setPermissions(Array.isArray(permissionsResult?.items) ? permissionsResult.items : []);
    } catch (cause: unknown) {
      if (isAbortError(cause) || controller.signal.aborted || !isCurrentRequest(current)) return;
      setError(extractErrorMessage(cause, '角色与权限列表读取失败'));
    } finally {
      if (isCurrentRequest(current) && !controller.signal.aborted) setLoading(false);
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    controllerRef.current = controller;
    const current = ++generation.current;
    if (sessionEpoch.current === adminSession.epoch()) {
      void Promise.all([
        apiGet<{ items: AdminRole[] }>('/api/v1/admin/roles', undefined, controller.signal),
        apiGet<{ items: PermissionItem[] }>('/api/v1/admin/permissions', undefined, controller.signal),
      ])
        .then(([rolesResult, permissionsResult]) => {
          if (!isCurrentRequest(current) || controller.signal.aborted) return;
          setRoles(Array.isArray(rolesResult?.items) ? rolesResult.items : []);
          setPermissions(Array.isArray(permissionsResult?.items) ? permissionsResult.items : []);
          setLoading(false);
        })
        .catch((cause: unknown) => {
          if (isAbortError(cause) || controller.signal.aborted || !isCurrentRequest(current)) return;
          setError(extractErrorMessage(cause, '角色与权限列表读取失败'));
          setLoading(false);
        });
    }

    const handleSessionChange = () => {
      if (sessionEpoch.current !== adminSession.epoch()) {
        generation.current += 1;
        controllerRef.current?.abort();
        setViewingRole(null);
        setRoles([]);
        setPermissions([]);
        setLoading(false);
        setError('登录账号已变化，请重新打开角色权限页面');
      }
    };
    window.addEventListener(ADMIN_SESSION_EVENT, handleSessionChange);
    window.addEventListener('storage', handleSessionChange);
    return () => {
      generation.current += 1;
      controller.abort();
      window.removeEventListener(ADMIN_SESSION_EVENT, handleSessionChange);
      window.removeEventListener('storage', handleSessionChange);
    };
  }, []);

  const rolePermSet = useMemo(() => new Set(viewingRole?.permissions || []), [viewingRole]);

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
      <Alert
        type="info"
        showIcon
        message="系统采用静态内置角色权限模型，仅支持只读查阅；账号绑定请在「管理员」页面调整。"
      />
      <div style={{ display: 'flex', justifyContent: 'flex-end' }}>
        <Button icon={<ReloadOutlined />} loading={loading} onClick={() => void load()}>
          刷新
        </Button>
      </div>
      {error && <LoadError title="角色与权限列表加载失败" detail={error} onRetry={() => void load()} />}

      <div className="wh-mob-card-stack">
        {roles.map((row) => (
          <MobileCard
            key={row.id}
            onClick={() => setViewingRole(row)}
            title={
              <span>
                {row.name}{' '}
                <Typography.Text code style={{ fontSize: 12 }}>
                  {row.code}
                </Typography.Text>
              </span>
            }
            status={
              <div style={{ display: 'flex', gap: 4 }}>
                {row.is_builtin && <Tag color="blue">内置</Tag>}
                {row.code === profile?.role && <Tag color="green">当前账号</Tag>}
              </div>
            }
            fields={[
              { label: '持有权限数', value: `${Array.isArray(row.permissions) ? row.permissions.length : 0} 项`, tabular: true },
              { label: '绑定管理员', value: `${row.user_count} 人`, tabular: true },
              ...(row.description ? [{ label: '说明', value: row.description, fullWidth: true }] : []),
            ]}
            actions={
              <Button size="small" type="primary" ghost icon={<SafetyOutlined />} onClick={() => setViewingRole(row)}>
                查看权限清单
              </Button>
            }
          />
        ))}
      </div>

      <MobileDetailView
        open={viewingRole !== null}
        onBack={() => setViewingRole(null)}
        backLabel="返回角色"
        title={viewingRole ? `${viewingRole.name} · 权限清单` : '权限清单'}
      >
        {viewingRole && (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
            <div className="wh-mob-card">
              <div style={{ fontSize: 13 }}>
                角色编码：<Typography.Text code>{viewingRole.code}</Typography.Text> · 共持有{' '}
                <strong>{viewingRole.permissions.length}</strong> 项权限
              </div>
              {viewingRole.description && (
                <Typography.Text type="secondary" style={{ fontSize: 12, display: 'block', marginTop: 4 }}>
                  {viewingRole.description}
                </Typography.Text>
              )}
            </div>

            <Collapse
              accordion
              items={groupedPermissions.map((group) => {
                const count = group.items.filter((item) => rolePermSet.has(item.code)).length;
                return {
                  key: group.module,
                  label: (
                    <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', width: '100%' }}>
                      <span style={{ fontWeight: 600 }}>{group.label}</span>
                      <Tag color={count > 0 ? 'blue' : 'default'}>
                        {count} / {group.items.length}
                      </Tag>
                    </div>
                  ),
                  children: (
                    <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                      {group.items.map((item) => {
                        const checked = rolePermSet.has(item.code);
                        const heldByActor = actorPermissions.has(item.code);
                        return (
                          <div
                            key={item.code}
                            style={{
                              padding: '8px 10px',
                              borderRadius: 8,
                              background: checked ? 'var(--admin-primary-soft)' : 'var(--admin-surface-subtle)',
                              border: '1px solid var(--admin-border-subtle)',
                            }}
                          >
                            <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
                              <span style={{ fontWeight: 500, fontSize: 13 }}>{item.name}</span>
                              <Tag color={checked ? 'green' : 'default'}>{checked ? '已授予' : '未授予'}</Tag>
                            </div>
                            <Typography.Text code style={{ fontSize: 11 }}>
                              {item.code}
                            </Typography.Text>
                            {!heldByActor && <Tag style={{ marginLeft: 6 }}>当前账号未持有</Tag>}
                            {item.description && (
                              <div style={{ fontSize: 12, color: 'var(--admin-text-secondary)', marginTop: 4 }}>
                                {item.description}
                              </div>
                            )}
                          </div>
                        );
                      })}
                    </div>
                  ),
                };
              })}
            />
          </div>
        )}
      </MobileDetailView>
    </div>
  );
}
