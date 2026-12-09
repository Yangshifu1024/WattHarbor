import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Alert, Button, Card, Checkbox, Drawer, Form, Input, Space, Table, Tag, Typography,
} from 'antd';
import { ReloadOutlined } from '@ant-design/icons';
import { apiGet, adminSession } from '../api/client';
import { isAbortError } from '../api/errorMessage';
import { ADMIN_SESSION_EVENT } from '../api/session';
import { useAdminSession } from '../context/AdminSessionContext';
import { LoadError } from '../components/LoadError';

const { Text } = Typography;

/**
 * 后台角色详情模型（基于后端静态只读角色枚举模型）。
 * 来源：GET /api/v1/admin/roles（需 admin_user.read 权限）。
 */
export interface AdminRole {
  /** 角色主键 ID。 */
  id: number;
  /** 角色编码（内置角色唯一编码）。 */
  code: string;
  /** 角色展示名称（1–128 字符）。 */
  name: string;
  /** 角色说明；未填写时为 null。 */
  description: string | null;
  /** 是否内置角色（静态权限模型下均为 true）。 */
  is_builtin: boolean;
  /** 有效记录标识；服务端未软删除时与 code 一致，可能为 null。 */
  active_code: string | null;
  /** 当前角色拥有的有效权限编码集合（已过滤退役权限）。 */
  permissions: string[];
  /** 当前绑定该角色的未删除后台管理员人数。 */
  user_count: number;
}

/**
 * 权限字典项模型。
 * 来源：GET /api/v1/admin/permissions（需 admin_user.read 权限）。
 */
export interface PermissionItem {
  /** 权限主键 ID。 */
  id: number;
  /** 权限编码，例如 admin_user.read。 */
  code: string;
  /** 权限中文名称。 */
  name: string;
  /** 所属模块编码（feedback.* 由服务端归入 device）。 */
  module: string;
  /** 权限说明。 */
  description: string;
}

interface RoleFormValues {
  code: string;
  name: string;
  description?: string;
  permissions: string[];
}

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

/** 按 moduleLabels 映射所属模块展示名称。 */

/** 从异常对象提取可读错误描述，缺失时回落到指定默认文案。 */
function extractErrorMessage(cause: unknown, fallback: string): string {
  if (cause instanceof Error && cause.message) return cause.message;
  if (cause && typeof cause === 'object' && 'message' in cause) {
    const text = (cause as { message?: unknown }).message;
    if (typeof text === 'string' && text) return text;
  }
  return fallback;
}

interface PermissionGroupPickerProps {
  value?: string[];
  onChange?: (next: string[]) => void;
  groups: Array<{ module: string; label: string; items: PermissionItem[] }>;
  actorPermissions: Set<string>;
  locked: boolean;
}

/**
 * 按模块分组的权限展示面板（静态权限模型下以只读锁定态呈现角色权限集合）。
 */
export function PermissionGroupPicker({
  value = [],
  groups,
  actorPermissions,
}: PermissionGroupPickerProps) {
  const selected = useMemo(() => new Set(value), [value]);

  if (groups.length === 0) {
    return <Text type="secondary">暂无可展示权限</Text>;
  }

  return (
    <Space direction="vertical" size="small" style={{ width: '100%' }}>
      {groups.map((group) => {
        const selectedCount = group.items.filter((item) => selected.has(item.code)).length;
        const allSelected = group.items.length > 0 && selectedCount === group.items.length;
        const partiallySelected = selectedCount > 0 && selectedCount < group.items.length;

        return (
          <Card
            key={group.module}
            size="small"
            title={(
              <Checkbox
                checked={allSelected}
                indeterminate={partiallySelected}
                disabled
              >
                <Text strong>{group.label}</Text>
                <Text type="secondary" style={{ marginLeft: 8, fontSize: 12 }}>
                  （已包含 {selectedCount} / {group.items.length}）
                </Text>
              </Checkbox>
            )}
          >
            <Space direction="vertical" size={6} style={{ width: '100%' }}>
              {group.items.map((item) => {
                const held = actorPermissions.has(item.code);
                const checked = selected.has(item.code);
                return (
                  <div key={item.code}>
                    <Checkbox checked={checked} disabled>
                      <Space size={6} wrap>
                        <span>{item.name}</span>
                        <Text type="secondary" code style={{ fontSize: 12 }}>{item.code}</Text>
                        {!held && <Tag>当前账号未持有</Tag>}
                      </Space>
                    </Checkbox>
                    {item.description && (
                      <div style={{ paddingLeft: 24 }}>
                        <Text type="secondary" style={{ fontSize: 12 }}>{item.description}</Text>
                      </div>
                    )}
                  </div>
                );
              })}
            </Space>
          </Card>
        );
      })}
    </Space>
  );
}

/**
 * 后台内置角色与权限字典只读页面。
 * 权限要求：查看列表需 admin_user.read；角色权限由服务端静态枚举统一管控，仅开放只读查阅。
 */
export default function RolesPage() {
  const [roles, setRoles] = useState<AdminRole[]>([]);
  const [permissions, setPermissions] = useState<PermissionItem[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [viewingRole, setViewingRole] = useState<AdminRole | null>(null);
  const [, bumpSession] = useState(0);
  const [form] = Form.useForm<RoleFormValues>();

  const sessionEpoch = useRef(adminSession.epoch());
  const generation = useRef(0);
  const controllerRef = useRef<AbortController | null>(null);
  const { profile, permissions: actorPermissions } = useAdminSession();
  const actor = { role: profile?.role || '', permissions: actorPermissions };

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
    void load();
    const handleSessionChange = () => {
      bumpSession((value) => value + 1);
      if (sessionEpoch.current !== adminSession.epoch()) {
        generation.current++;
        controllerRef.current?.abort();
        setViewingRole(null);
        setRoles([]);
        setPermissions([]);
        setLoading(false);
        form.resetFields();
        setError('登录账号已变化，请重新打开角色权限页面');
      }
    };
    window.addEventListener(ADMIN_SESSION_EVENT, handleSessionChange);
    window.addEventListener('storage', handleSessionChange);
    return () => {
      generation.current++;
      controllerRef.current?.abort();
      window.removeEventListener(ADMIN_SESSION_EVENT, handleSessionChange);
      window.removeEventListener('storage', handleSessionChange);
    };
  }, [load, form]);

  const openRole = (role: AdminRole) => {
    form.resetFields();
    form.setFieldsValue({
      code: role.code,
      name: role.name,
      description: role.description ?? '',
      permissions: role.permissions,
    });
    setViewingRole(role);
  };

  const closeDrawer = () => {
    setViewingRole(null);
    form.resetFields();
  };

  return (
    <div className="page-container">
      <Alert
        type="info"
        showIcon
        style={{ marginBottom: 12 }}
        message="当前系统采用静态内置角色模型（customer_admin / customer_ops / customer_cs / customer_finance），角色与权限矩阵由后端代码统一维护，页面仅支持只读查阅；账号绑定请在「后台账号」页面管理。"
      />
      <Space style={{ marginBottom: 12 }} wrap>
        <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>刷新</Button>
      </Space>
      {error && <LoadError title="角色与权限列表加载失败" detail={error} onRetry={() => void load()} />}
      <Table<AdminRole>
        size="middle"
        rowKey="id"
        loading={loading}
        dataSource={roles}
        pagination={false}
        scroll={{ x: 900 }}
        columns={[
          {
            title: '角色名称',
            dataIndex: 'name',
            width: 220,
            render: (value: string, row) => (
              <Space size={6} wrap>
                <Text strong>{value}</Text>
                {row.is_builtin && <Tag color="blue">内置</Tag>}
                {row.code === actor.role && <Tag color="green">当前账号</Tag>}
              </Space>
            ),
          },
          {
            title: '角色编码',
            dataIndex: 'code',
            width: 180,
            render: (value: string) => <Text code>{value}</Text>,
          },
          {
            title: '说明',
            dataIndex: 'description',
            ellipsis: true,
            render: (value: string | null) => value || '—',
          },
          {
            title: '权限数',
            dataIndex: 'permissions',
            width: 110,
            render: (value: string[]) => `${Array.isArray(value) ? value.length : 0} 项`,
          },
          {
            title: '使用人数',
            dataIndex: 'user_count',
            width: 110,
          },
          {
            title: '操作',
            fixed: 'right',
            width: 140,
            render: (_, row) => (
              <Button type="link" onClick={() => openRole(row)}>查看权限</Button>
            ),
          },
        ]}
      />

      <Drawer
        title={viewingRole ? `角色权限详情：${viewingRole.name}` : '角色权限'}
        width={680}
        open={viewingRole !== null}
        onClose={closeDrawer}
        destroyOnHidden
        footer={(
          <Space style={{ display: 'flex', justifyContent: 'flex-end' }}>
            <Button onClick={closeDrawer}>关闭</Button>
          </Space>
        )}
      >
        {viewingRole && (
          <Form form={form} layout="vertical" disabled>
            <Form.Item name="code" label="角色编码">
              <Input maxLength={64} disabled />
            </Form.Item>
            <Form.Item name="name" label="角色名称">
              <Input maxLength={128} disabled />
            </Form.Item>
            <Form.Item name="description" label="说明">
              <Input.TextArea rows={2} maxLength={255} disabled />
            </Form.Item>
            <Form.Item
              name="permissions"
              label={`权限集合（当前 ${viewingRole.permissions.length} 项）`}
            >
              <PermissionGroupPicker
                groups={groupedPermissions}
                actorPermissions={actor.permissions}
                locked
              />
            </Form.Item>
          </Form>
        )}
      </Drawer>
    </div>
  );
}
