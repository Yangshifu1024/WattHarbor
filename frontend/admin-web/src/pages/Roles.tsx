import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Alert, App, Button, Card, Checkbox, Drawer, Form, Input, Popconfirm, Space, Table, Tag, Tooltip, Typography,
} from 'antd';
import { PlusOutlined, ReloadOutlined } from '@ant-design/icons';
import { apiDelete, apiGet, apiPost, apiPut, adminSession } from '../api/client';
import type { SessionProfile } from '../api/session';
import { LoadError } from '../components/LoadError';

const { Paragraph, Text } = Typography;

/**
 * 后台角色详情模型。
 * 来源：GET /api/v1/admin/roles（需 admin_user.read 权限）。
 */
export interface AdminRole {
  /** 角色主键 ID。 */
  id: number;
  /** 角色编码（小写字母开头，3–64 位小写字母、数字或下划线）。 */
  code: string;
  /** 角色展示名称（1–128 字符）。 */
  name: string;
  /** 角色说明；未填写时为 null。 */
  description: string | null;
  /** 是否内置角色；内置角色的权限集合由服务端锁定且不可删除。 */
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
  /** 权限编码，例如 role.create。 */
  code: string;
  /** 权限中文名称。 */
  name: string;
  /** 所属模块编码（feedback.* 由服务端归入 device）。 */
  module: string;
  /** 权限说明，服务端 COALESCE 为空串或说明文本。 */
  description: string;
}

type DrawerState =
  | { mode: 'create' }
  | { mode: 'edit'; role: AdminRole }
  | { mode: 'view'; role: AdminRole };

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

const ROLE_CODE_PATTERN = /^[a-z][a-z0-9_]{2,63}$/;

/** 从本地会话缓存读取当前管理员角色编码与权限集合。 */
function readActorSession(): { role: string; permissions: Set<string> } {
  try {
    const info = JSON.parse(localStorage.getItem('cp_admin') || 'null');
    const role = typeof info?.role === 'string' ? info.role : '';
    const permissions = Array.isArray(info?.permissions)
      ? info.permissions.filter((item: unknown): item is string => typeof item === 'string' && item.length > 0)
      : [];
    return { role, permissions: new Set(permissions) };
  } catch {
    return { role: '', permissions: new Set() };
  }
}

/** 返回角色不可删除的原因；允许删除时返回空串。 */
function deleteDisabledReason(row: AdminRole, actorRole: string): string {
  if (row.is_builtin) return '内置角色不可删除：它承载系统内置的访问权限';
  if (row.code === actorRole) return '不能删除自己正在使用的角色';
  if (row.user_count > 0) return '该角色下仍有账号，请先改派后再删除';
  return '';
}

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
 * 按模块分组的权限勾选面板。
 * 约束：当前操作者未持有的权限不可新授予；模块「全选」仅切换当前操作者已持有的权限。
 */
export function PermissionGroupPicker({
  value = [],
  onChange,
  groups,
  actorPermissions,
  locked,
}: PermissionGroupPickerProps) {
  const selected = useMemo(() => new Set(value), [value]);

  const updateCodes = (codes: string[]) => {
    onChange?.(codes);
  };

  const toggleItem = (code: string, checked: boolean) => {
    if (locked) return;
    if (checked && !actorPermissions.has(code)) return;
    const next = new Set(selected);
    if (checked) next.add(code);
    else next.delete(code);
    updateCodes(Array.from(next));
  };

  const toggleGroup = (items: PermissionItem[], checked: boolean) => {
    if (locked) return;
    const next = new Set(selected);
    for (const item of items) {
      if (actorPermissions.has(item.code)) {
        if (checked) next.add(item.code);
        else next.delete(item.code);
      }
    }
    updateCodes(Array.from(next));
  };

  if (groups.length === 0) {
    return <Text type="secondary">暂无可分配权限</Text>;
  }

  return (
    <Space direction="vertical" size="small" style={{ width: '100%' }}>
      {groups.map((group) => {
        const grantable = group.items.filter((item) => actorPermissions.has(item.code));
        const selectedGrantableCount = grantable.filter((item) => selected.has(item.code)).length;
        const allGrantableSelected = grantable.length > 0 && selectedGrantableCount === grantable.length;
        const partiallySelected = selectedGrantableCount > 0 && selectedGrantableCount < grantable.length;

        return (
          <Card
            key={group.module}
            size="small"
            title={(
              <Checkbox
                checked={allGrantableSelected}
                indeterminate={partiallySelected}
                disabled={locked || grantable.length === 0}
                onChange={(event) => toggleGroup(group.items, event.target.checked)}
              >
                <Text strong>{group.label}</Text>
                <Text type="secondary" style={{ marginLeft: 8, fontSize: 12 }}>
                  （已选 {group.items.filter((item) => selected.has(item.code)).length} / {group.items.length}）
                </Text>
              </Checkbox>
            )}
          >
            <Space direction="vertical" size={6} style={{ width: '100%' }}>
              {group.items.map((item) => {
                const held = actorPermissions.has(item.code);
                const checked = selected.has(item.code);
                // 未持有的权限不允许新勾选；若既有自定义角色残留了未持有项，保留取消勾选的可能。
                const disabled = locked || (!held && !checked);
                return (
                  <div key={item.code}>
                    <Checkbox
                      checked={checked}
                      disabled={disabled}
                      onChange={(event) => toggleItem(item.code, event.target.checked)}
                    >
                      <Space size={6} wrap>
                        <span>{item.name}</span>
                        <Text type="secondary" code style={{ fontSize: 12 }}>{item.code}</Text>
                        {!held && <Tag>未持有</Tag>}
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
 * 后台角色与权限管理页面。
 * 权限要求：查看列表需 admin_user.read，新建/编辑/删除分别需 role.create / role.update / role.delete。
 */
export default function RolesPage() {
  const { message } = App.useApp();
  const [roles, setRoles] = useState<AdminRole[]>([]);
  const [permissions, setPermissions] = useState<PermissionItem[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [drawer, setDrawer] = useState<DrawerState | null>(null);
  const [saving, setSaving] = useState(false);
  const [, bumpSession] = useState(0);
  const [form] = Form.useForm<RoleFormValues>();

  const sessionEpoch = useRef(adminSession.epoch());
  const generation = useRef(0);
  const submitting = useRef(false);

  const actor = readActorSession();
  const canCreate = actor.permissions.has('role.create');
  const canUpdate = actor.permissions.has('role.update');
  const canDelete = actor.permissions.has('role.delete');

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
    const current = ++generation.current;
    setLoading(true);
    setError('');
    try {
      const [rolesResult, permissionsResult] = await Promise.all([
        apiGet<{ items: AdminRole[] }>('/api/v1/admin/roles'),
        apiGet<{ items: PermissionItem[] }>('/api/v1/admin/permissions'),
      ]);
      if (!isCurrentRequest(current)) return;
      setRoles(Array.isArray(rolesResult?.items) ? rolesResult.items : []);
      setPermissions(Array.isArray(permissionsResult?.items) ? permissionsResult.items : []);
    } catch (cause: unknown) {
      if (!isCurrentRequest(current)) return;
      setError(extractErrorMessage(cause, '角色与权限列表读取失败'));
    } finally {
      if (isCurrentRequest(current)) setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
    const handleSessionChange = () => {
      bumpSession((value) => value + 1);
      if (sessionEpoch.current !== adminSession.epoch()) {
        generation.current++;
        setDrawer(null);
        setRoles([]);
        setPermissions([]);
        setLoading(false);
        form.resetFields();
        setError('登录账号已变化，请重新打开角色权限页面');
      }
    };
    window.addEventListener('cp-session', handleSessionChange);
    window.addEventListener('storage', handleSessionChange);
    return () => {
      generation.current++;
      window.removeEventListener('cp-session', handleSessionChange);
      window.removeEventListener('storage', handleSessionChange);
    };
  }, [load, form]);

  const openCreate = () => {
    form.resetFields();
    form.setFieldsValue({ code: '', name: '', description: '', permissions: [] });
    setDrawer({ mode: 'create' });
  };

  const openRole = (role: AdminRole, mode: 'edit' | 'view') => {
    form.resetFields();
    form.setFieldsValue({
      code: role.code,
      name: role.name,
      description: role.description ?? '',
      permissions: role.permissions,
    });
    setDrawer({ mode, role });
  };

  const closeDrawer = () => {
    if (saving || submitting.current) return;
    setDrawer(null);
    form.resetFields();
  };

  const submitDrawer = async () => {
    if (!drawer || drawer.mode === 'view') return;
    if (submitting.current || sessionEpoch.current !== adminSession.epoch()) return;
    const current = generation.current;
    submitting.current = true;
    setSaving(true);
    try {
      const values = await form.validateFields();
      if (!isCurrentRequest(current)) return;

      const description = values.description?.trim() ? values.description.trim() : null;
      const name = values.name.trim();

      if (drawer.mode === 'create') {
        await apiPost<{ id: number }>('/api/v1/admin/roles', {
          code: values.code.trim(),
          name,
          description,
          permissions: values.permissions,
        });
        if (!isCurrentRequest(current)) return;
        message.success('角色已创建');
      } else {
        const editing = drawer.role;
        // 后端更新角色前仍要求 Input::validate 校验 code 格式，且 Input::grants 校验提交的每项权限都由操作者持有。
        // 内置角色权限在写库阶段会被服务端强制锁定保留原权限集合，因此这里发送当前操作者持有的有效权限子集即可，
        // 既避免因操作者未持有全部内置权限而被拒绝，也不改变内置角色原有权限。
        const submitPermissions = editing.is_builtin
          ? (() => {
            const intersection = editing.permissions.filter((code) => actor.permissions.has(code));
            return intersection.length > 0 ? intersection : Array.from(actor.permissions);
          })()
          : values.permissions;

        const result = await apiPut<{ id: number; permissions_locked?: boolean }>(
          `/api/v1/admin/roles/${editing.id}`,
          {
            code: editing.code,
            name,
            description,
            permissions: submitPermissions,
          },
        );
        if (!isCurrentRequest(current)) return;
        message.success(
          result?.permissions_locked
            ? '角色名称与说明已更新（内置角色权限保持不变）'
            : '角色已更新',
        );
      }

      setDrawer(null);
      form.resetFields();
      await load();
      void adminSession.syncProfile(() => apiGet<SessionProfile>('/api/v1/admin/auth/me')).catch(() => undefined);
    } catch (cause: unknown) {
      if (!isCurrentRequest(current)) return;
      if (cause && typeof cause === 'object' && 'errorFields' in cause) return;
      message.error(extractErrorMessage(cause, '保存角色失败'));
    } finally {
      submitting.current = false;
      if (isCurrentRequest(current)) setSaving(false);
    }
  };

  const removeRole = async (row: AdminRole) => {
    if (submitting.current || sessionEpoch.current !== adminSession.epoch()) return;
    const current = generation.current;
    submitting.current = true;
    setSaving(true);
    try {
      await apiDelete<{ id: number }>(`/api/v1/admin/roles/${row.id}`);
      if (!isCurrentRequest(current)) return;
      message.success('角色已删除');
      await load();
    } catch (cause: unknown) {
      if (!isCurrentRequest(current)) return;
      message.error(extractErrorMessage(cause, '删除角色失败'));
    } finally {
      submitting.current = false;
      if (isCurrentRequest(current)) setSaving(false);
    }
  };

  const isViewMode = drawer?.mode === 'view';
  const editingRole = drawer && drawer.mode !== 'create' ? drawer.role : null;
  const isBuiltinEdit = drawer?.mode === 'edit' && drawer.role.is_builtin;
  const customHasUnheld = drawer?.mode === 'edit'
    && !drawer.role.is_builtin
    && drawer.role.permissions.some((code) => !actor.permissions.has(code));

  const drawerTitle = drawer?.mode === 'create'
    ? '新建角色'
    : drawer?.mode === 'edit'
      ? `编辑角色：${drawer.role.name}`
      : drawer?.mode === 'view'
        ? `角色权限详情：${drawer.role.name}`
        : '角色权限';

  return (
    <div className="page-container">
      <Space style={{ marginBottom: 12 }} wrap>
        <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>刷新</Button>
        {canCreate && (
          <Button type="primary" icon={<PlusOutlined />} onClick={openCreate}>新建角色</Button>
        )}
      </Space>
      {error && <LoadError title="角色与权限列表加载失败" detail={error} onRetry={() => void load()} />}
      <Table<AdminRole>
        size="middle"
        rowKey="id"
        loading={loading}
        dataSource={roles}
        pagination={false}
        scroll={{ x: 960 }}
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
            width: 220,
            render: (_, row) => {
              const reason = deleteDisabledReason(row, actor.role);
              return (
                <Space size={0}>
                  {canUpdate ? (
                    <Button type="link" onClick={() => openRole(row, 'edit')}>编辑</Button>
                  ) : (
                    <Button type="link" onClick={() => openRole(row, 'view')}>查看权限</Button>
                  )}
                  {canDelete && (
                    reason ? (
                      <Tooltip title={reason}>
                        <span>
                          <Button type="link" danger disabled>删除</Button>
                        </span>
                      </Tooltip>
                    ) : (
                      <Popconfirm
                        title={`删除角色 ${row.name}（${row.code}）？`}
                        description="软删除后将无法再为管理员分配该角色。"
                        onConfirm={() => void removeRole(row)}
                      >
                        <Button type="link" danger loading={saving}>删除</Button>
                      </Popconfirm>
                    )
                  )}
                </Space>
              );
            },
          },
        ]}
      />

      <Drawer
        title={drawerTitle}
        width={680}
        open={drawer !== null}
        onClose={closeDrawer}
        closable={!saving}
        maskClosable={!saving}
        destroyOnHidden
        footer={isViewMode ? (
          <Space style={{ display: 'flex', justifyContent: 'flex-end' }}>
            <Button onClick={closeDrawer}>关闭</Button>
          </Space>
        ) : (
          <Space style={{ display: 'flex', justifyContent: 'flex-end' }}>
            <Button onClick={closeDrawer} disabled={saving}>取消</Button>
            <Button type="primary" onClick={() => void submitDrawer()} loading={saving}>
              {drawer?.mode === 'create' ? '创建角色' : '保存修改'}
            </Button>
          </Space>
        )}
      >
        {drawer && (
          <Form form={form} layout="vertical" disabled={saving || isViewMode}>
            {isBuiltinEdit && (
              <Alert
                type="info"
                showIcon
                style={{ marginBottom: 16 }}
                message="内置角色权限已锁定，仅可修改名称和说明。"
              />
            )}
            {customHasUnheld && (
              <Alert
                type="warning"
                showIcon
                style={{ marginBottom: 16 }}
                message="该角色包含当前账号未持有的权限，保存前需先取消未持有项或由持有对应权限的管理员编辑。"
              />
            )}
            {drawer.mode === 'create' && (
              <Paragraph type="secondary">
                角色编码创建后不可修改；新角色仅可从当前登录账号已持有的权限中选择。
              </Paragraph>
            )}
            <Form.Item
              name="code"
              label="角色编码"
              rules={drawer.mode === 'create' ? [
                { required: true, message: '请输入角色编码' },
                { pattern: ROLE_CODE_PATTERN, message: '须以小写字母开头，由 3–64 位小写字母、数字或下划线组成' },
              ] : undefined}
            >
              <Input
                maxLength={64}
                disabled={drawer.mode !== 'create'}
                placeholder="例如：ops_supervisor"
              />
            </Form.Item>
            <Form.Item
              name="name"
              label="角色名称"
              rules={[
                { required: true, message: '请输入角色名称' },
                {
                  validator: async (_, value: string | undefined) => {
                    const trimmed = (value || '').trim();
                    if (!trimmed) throw new Error('角色名称不能为空白');
                    if (Array.from(trimmed).length > 128) throw new Error('角色名称最多 128 个字符');
                  },
                },
              ]}
            >
              <Input maxLength={128} placeholder="例如：运营主管" />
            </Form.Item>
            <Form.Item
              name="description"
              label="说明"
              rules={[
                {
                  validator: async (_, value: string | undefined) => {
                    if (value && Array.from(value.trim()).length > 255) {
                      throw new Error('说明最多 255 个字符');
                    }
                  },
                },
              ]}
            >
              <Input.TextArea rows={2} maxLength={255} placeholder="可选，简述该角色的职责范围" />
            </Form.Item>
            <Form.Item
              name="permissions"
              label={editingRole ? `权限集合（当前 ${editingRole.permissions.length} 项）` : '权限集合'}
              rules={isViewMode || isBuiltinEdit ? undefined : [
                {
                  validator: async (_, value: string[] | undefined) => {
                    const codes = Array.isArray(value) ? value : [];
                    if (codes.length === 0) throw new Error('请至少选择一项权限');
                    const unheld = codes.filter((code) => !actor.permissions.has(code));
                    if (unheld.length > 0) {
                      throw new Error(`包含当前账号未持有的权限：${unheld.join('、')}`);
                    }
                  },
                },
              ]}
            >
              <PermissionGroupPicker
                groups={groupedPermissions}
                actorPermissions={actor.permissions}
                locked={isViewMode || isBuiltinEdit}
              />
            </Form.Item>
          </Form>
        )}
      </Drawer>
    </div>
  );
}
