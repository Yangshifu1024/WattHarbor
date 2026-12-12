import { DeleteOutlined, EditOutlined, KeyOutlined, LockOutlined, PlusOutlined, UnlockOutlined } from '@ant-design/icons';
import { Alert, App, Button, Form, Input, Select, Tag, Typography } from 'antd';
import { useCallback, useEffect, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { adminSession, apiDelete, apiGet, apiPost, apiPut } from '../../api/client';
import { errorText, isAbortError, isFormValidationError } from '../../api/errorMessage';
import type { SessionProfile } from '../../api/session';
import { LoadError } from '../../components/LoadError';
import { useAdminSession } from '../../context/AdminSessionContext';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import { formatTime } from '../../utils/time';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileConfirmSheet } from '../components/MobileConfirmSheet';
import { MobileCopyText } from '../components/MobileCopyText';

interface AdminUser {
  id: number;
  username: string;
  display_name: string | null;
  role_id: number | null;
  role_code: string | null;
  role_name: string | null;
  phone: string | null;
  email: string | null;
  status: string;
  mfa_enabled: boolean;
  last_login_at: string | null;
  locked_until: string | null;
  failed_login_count: number;
}

interface Role {
  id: number;
  name: string;
  code: string;
}

const statusMeta: Record<string, { color: string; label: string }> = {
  active: { color: 'green', label: '正常' },
  disabled: { color: 'red', label: '已停用' },
  locked: { color: 'orange', label: '已锁定' },
};

/**
 * 移动端管理员账号管理：
 * 管理员卡片 + 角色徽标 + BottomSheet 新建/编辑/重置密码/MFA（不预填验证码） + 删除确认 Sheet。
 */
export default function MobileAdminUsers() {
  const navigate = useNavigate();
  const { message } = App.useApp();
  const { profile } = useAdminSession();
  const isSelf = (row: AdminUser) => profile?.admin_user_id === row.id;

  const [roles, setRoles] = useState<Role[]>([]);
  const [rolesError, setRolesError] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<AdminUser | null>(null);
  const [resetting, setResetting] = useState<AdminUser | null>(null);
  const [deleting, setDeleting] = useState<AdminUser | null>(null);
  const [mfa, setMfa] = useState<{ user: AdminUser; secret: string; uri: string } | null>(null);
  const [saving, setSaving] = useState(false);
  const [rowBusy, setRowBusy] = useState<{ id: number; action: 'unlock' | 'mfa' | 'disable' } | null>(null);

  const [createForm] = Form.useForm();
  const [editForm] = Form.useForm();
  const [resetForm] = Form.useForm();
  const [mfaForm] = Form.useForm();

  const list = useMobileListPagination<AdminUser>({
    getKey: (item) => item.id,
    errorFallback: '管理员列表读取失败',
    deps: [],
    fetchPage: useCallback(
      (page, pageSize, signal) =>
        apiGet<{ items: AdminUser[]; total: number }>(
          `/api/v1/admin/admin-users?page=${page}&page_size=${pageSize}`,
          undefined,
          signal,
        ),
      [],
    ),
  });

  const loadRoles = useCallback(async (signal?: AbortSignal) => {
    try {
      const data = await apiGet<{ items: Role[] }>('/api/v1/admin/roles', undefined, signal);
      if (signal?.aborted) return;
      setRoles(data.items || []);
      setRolesError(null);
    } catch (e: unknown) {
      if (isAbortError(e) || signal?.aborted) return;
      setRoles([]);
      setRolesError(errorText(e, '角色列表读取失败'));
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    void apiGet<{ items: Role[] }>('/api/v1/admin/roles', undefined, controller.signal)
      .then((data) => {
        if (controller.signal.aborted) return;
        setRoles(data.items || []);
        setRolesError(null);
      })
      .catch((e: unknown) => {
        if (isAbortError(e) || controller.signal.aborted) return;
        setRoles([]);
        setRolesError(errorText(e, '角色列表读取失败'));
      });
    return () => controller.abort();
  }, []);

  const create = async () => {
    if (saving || rowBusy) return;
    try {
      const values = await createForm.validateFields();
      setSaving(true);
      await apiPost('/api/v1/admin/admin-users', values);
      message.success('账号已创建');
      setCreating(false);
      createForm.resetFields();
      await list.refresh();
    } catch (e: unknown) {
      if (!isFormValidationError(e)) message.error(errorText(e, '创建失败'));
    } finally {
      setSaving(false);
    }
  };

  const update = async () => {
    if (!editing || saving || rowBusy) return;
    try {
      const values = await editForm.validateFields();
      setSaving(true);
      const result = await apiPut<{ sessions_revoked: boolean }>(`/api/v1/admin/admin-users/${editing.id}`, values);
      message.success(result.sessions_revoked ? '账号已更新，原有会话已失效' : '账号已更新');
      setEditing(null);
      await list.refresh();
      void adminSession.syncProfile(() => apiGet<SessionProfile>('/api/v1/admin/auth/me')).catch(() => undefined);
    } catch (e: unknown) {
      if (!isFormValidationError(e)) message.error(errorText(e, '更新失败'));
    } finally {
      setSaving(false);
    }
  };

  const remove = async () => {
    if (!deleting || saving) return;
    setSaving(true);
    try {
      await apiDelete(`/api/v1/admin/admin-users/${deleting.id}`);
      message.success('账号已删除');
      setDeleting(null);
      await list.refresh();
    } catch (e: unknown) {
      message.error(errorText(e, '删除失败'));
    } finally {
      setSaving(false);
    }
  };

  const unlock = async (row: AdminUser) => {
    if (saving || rowBusy) return;
    setRowBusy({ id: row.id, action: 'unlock' });
    try {
      await apiPost(`/api/v1/admin/admin-users/${row.id}/unlock`, {});
      message.success('账号已解锁');
      await list.refresh();
    } catch (e: unknown) {
      message.error(errorText(e, '解锁失败'));
    } finally {
      setRowBusy(null);
    }
  };

  const resetPassword = async () => {
    if (!resetting || saving || rowBusy) return;
    try {
      const values = await resetForm.validateFields();
      setSaving(true);
      await apiPost(`/api/v1/admin/admin-users/${resetting.id}/reset-password`, { new_password: values.new_password });
      message.success('密码已重置，该账号所有会话已失效');
      setResetting(null);
      resetForm.resetFields();
      await list.refresh();
    } catch (e: unknown) {
      if (!isFormValidationError(e)) message.error(errorText(e, '重置失败'));
    } finally {
      setSaving(false);
    }
  };

  const enrolMFA = async (row: AdminUser) => {
    if (saving || rowBusy) return;
    setRowBusy({ id: row.id, action: 'mfa' });
    try {
      const result = await apiPost<{ secret: string; otpauth_uri: string }>(`/api/v1/admin/admin-users/${row.id}/mfa`, {
        action: 'enrol',
      });
      setMfa({ user: row, secret: result.secret, uri: result.otpauth_uri });
      mfaForm.resetFields();
      mfaForm.setFieldsValue({ secret: result.secret });
    } catch (e: unknown) {
      message.error(errorText(e, '生成密钥失败'));
    } finally {
      setRowBusy(null);
    }
  };

  const confirmMFA = async () => {
    if (!mfa || saving || rowBusy) return;
    try {
      const values = await mfaForm.validateFields();
      setSaving(true);
      await apiPost(`/api/v1/admin/admin-users/${mfa.user.id}/mfa`, {
        action: 'confirm',
        secret: values.secret,
        code: values.code,
      });
      message.success('双因素认证已启用');
      setMfa(null);
      await list.refresh();
    } catch (e: unknown) {
      if (!isFormValidationError(e)) message.error(errorText(e, '确认失败'));
    } finally {
      setSaving(false);
    }
  };

  const disableMFA = async (row: AdminUser) => {
    if (saving || rowBusy) return;
    setRowBusy({ id: row.id, action: 'disable' });
    try {
      await apiPost(`/api/v1/admin/admin-users/${row.id}/mfa`, { action: 'disable' });
      message.success('双因素认证已关闭');
      await list.refresh();
    } catch (e: unknown) {
      message.error(errorText(e, '关闭失败'));
    } finally {
      setRowBusy(null);
    }
  };

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
      <div style={{ display: 'flex', justifyContent: 'flex-end' }}>
        <Button type="primary" icon={<PlusOutlined />} style={{ minHeight: 44 }} onClick={() => setCreating(true)}>
          新建管理员
        </Button>
      </div>

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="管理员列表加载失败"
        unit="个"
        hasMore={list.hasMore}
        getKey={(item) => item.id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(row) => (
          <MobileCard
            title={
              <span>
                {row.display_name || row.username}{' '}
                <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                  ({row.username})
                </Typography.Text>
              </span>
            }
            status={<Tag color={statusMeta[row.status]?.color}>{statusMeta[row.status]?.label || row.status}</Tag>}
            fields={[
              {
                label: '角色',
                value: row.role_name || row.role_code ? (
                  <Tag>{row.role_name && row.role_code ? `${row.role_name}（${row.role_code}）` : row.role_name || row.role_code}</Tag>
                ) : (
                  `ID ${row.role_id ?? '—'}`
                ),
                fullWidth: true,
              },
              {
                label: '双因素认证',
                value: <Tag color={row.mfa_enabled ? 'green' : 'default'}>{row.mfa_enabled ? '已启用' : '未启用'}</Tag>,
              },
              { label: '登录失败次数', value: row.failed_login_count, tabular: true },
            ]}
            footerLeft={`最近登录：${row.last_login_at ? formatTime(row.last_login_at) : '从未登录'}`}
            actions={
              <>
                <Button
                  size="small"
                  icon={<EditOutlined />}
                  onClick={() => {
                    setEditing(row);
                    editForm.setFieldsValue(row);
                  }}
                >
                  编辑
                </Button>
                <Button
                  size="small"
                  icon={<LockOutlined />}
                  onClick={() => {
                    setResetting(row);
                    resetForm.resetFields();
                  }}
                >
                  改密
                </Button>
                {row.status === 'locked' ? (
                  <Button
                    size="small"
                    icon={<UnlockOutlined />}
                    loading={rowBusy?.id === row.id && rowBusy.action === 'unlock'}
                    onClick={() => void unlock(row)}
                  >
                    解锁
                  </Button>
                ) : (
                  <Button
                    size="small"
                    icon={<KeyOutlined />}
                    loading={rowBusy?.id === row.id && rowBusy.action === 'mfa'}
                    onClick={() => (isSelf(row) ? navigate('/security') : void enrolMFA(row))}
                  >
                    MFA
                  </Button>
                )}
                {row.mfa_enabled && (
                  <Button
                    size="small"
                    danger
                    loading={rowBusy?.id === row.id && rowBusy.action === 'disable'}
                    onClick={() => (isSelf(row) ? navigate('/security') : void disableMFA(row))}
                  >
                    关 MFA
                  </Button>
                )}
                <Button size="small" danger icon={<DeleteOutlined />} onClick={() => setDeleting(row)}>
                  删除
                </Button>
              </>
            }
          />
        )}
      />

      {/* 新建管理员 */}
      <BottomSheet
        open={creating}
        onClose={() => !saving && setCreating(false)}
        title="新建管理员"
        saving={saving}
        footer={
          <>
            <Button disabled={saving} onClick={() => setCreating(false)}>
              取消
            </Button>
            <Button type="primary" loading={saving} onClick={() => void create()}>
              创建
            </Button>
          </>
        }
      >
        <Typography.Paragraph type="secondary" style={{ fontSize: 12 }}>
          只能分配不超出自己权限的角色。
        </Typography.Paragraph>
        <Form form={createForm} layout="vertical" disabled={saving}>
          <Form.Item
            name="username"
            label="用户名"
            rules={[{ required: true }, { pattern: /^[A-Za-z0-9_.-]{3,64}$/, message: '3–64 位英文、数字、_ . -' }]}
          >
            <Input maxLength={64} />
          </Form.Item>
          <Form.Item name="display_name" label="显示名" rules={[{ max: 128 }]}>
            <Input maxLength={128} />
          </Form.Item>
          <Form.Item name="password" label="初始密码" rules={[{ required: true, min: 12, message: '至少 12 位' }]}>
            <Input.Password autoComplete="new-password" />
          </Form.Item>
          {rolesError && <LoadError title="角色列表加载失败" detail={rolesError} onRetry={() => void loadRoles()} />}
          <Form.Item name="role_id" label="角色" rules={[{ required: true, message: '请选择角色' }]}>
            <Select options={roles.map((r) => ({ value: r.id, label: `${r.name}（${r.code}）` }))} />
          </Form.Item>
          <Form.Item name="phone" label="手机号" rules={[{ max: 32 }]}>
            <Input maxLength={32} inputMode="tel" />
          </Form.Item>
        </Form>
      </BottomSheet>

      {/* 编辑管理员 */}
      <BottomSheet
        open={Boolean(editing)}
        onClose={() => !saving && setEditing(null)}
        title={`编辑账号 ${editing?.username || ''}`}
        saving={saving}
        footer={
          <>
            <Button disabled={saving} onClick={() => setEditing(null)}>
              取消
            </Button>
            <Button type="primary" loading={saving} onClick={() => void update()}>
              保存
            </Button>
          </>
        }
      >
        <Typography.Paragraph type="secondary" style={{ fontSize: 12 }}>
          修改角色会立即使该账号已签发的会话失效。
        </Typography.Paragraph>
        <Form form={editForm} layout="vertical" disabled={saving}>
          <Form.Item name="display_name" label="显示名" rules={[{ max: 128 }]}>
            <Input maxLength={128} />
          </Form.Item>
          {rolesError && <LoadError title="角色列表加载失败" detail={rolesError} onRetry={() => void loadRoles()} />}
          <Form.Item name="role_id" label="角色">
            <Select options={roles.map((r) => ({ value: r.id, label: `${r.name}（${r.code}）` }))} />
          </Form.Item>
          <Form.Item name="phone" label="手机号" rules={[{ max: 32 }]}>
            <Input maxLength={32} inputMode="tel" />
          </Form.Item>
          <Form.Item name="email" label="邮箱" rules={[{ type: 'email' }]}>
            <Input maxLength={128} />
          </Form.Item>
          <Form.Item name="status" label="状态">
            <Select options={[{ value: 'active', label: '正常' }, { value: 'disabled', label: '停用' }]} />
          </Form.Item>
        </Form>
      </BottomSheet>

      {/* 重置密码 */}
      <BottomSheet
        open={Boolean(resetting)}
        onClose={() => !saving && setResetting(null)}
        title={`重置 ${resetting?.username || ''} 的密码`}
        saving={saving}
        footer={
          <>
            <Button disabled={saving} onClick={() => setResetting(null)}>
              取消
            </Button>
            <Button type="primary" danger loading={saving} onClick={() => void resetPassword()}>
              确认重置
            </Button>
          </>
        }
      >
        <Alert type="warning" showIcon message="重置后该账号的所有登录会话会立即失效。" style={{ marginBottom: 12 }} />
        <Form form={resetForm} layout="vertical" disabled={saving}>
          <Form.Item name="new_password" label="新密码" rules={[{ required: true, min: 12, message: '至少 12 位' }]}>
            <Input.Password autoComplete="new-password" />
          </Form.Item>
        </Form>
      </BottomSheet>

      {/* 启用 MFA */}
      <BottomSheet
        open={Boolean(mfa)}
        onClose={() => !saving && setMfa(null)}
        title={`为 ${mfa?.user.username || ''} 启用 MFA`}
        saving={saving}
        footer={
          <>
            <Button disabled={saving} onClick={() => setMfa(null)}>
              取消
            </Button>
            <Button type="primary" loading={saving} onClick={() => void confirmMFA()}>
              确认启用
            </Button>
          </>
        }
      >
        <Typography.Paragraph style={{ fontSize: 13 }}>
          把密钥加入验证器 App，然后用其生成的 6 位验证码完成确认。未确认前该密钥不会生效。
        </Typography.Paragraph>
        {mfa && (
          <div style={{ marginBottom: 12 }}>
            <Typography.Text type="secondary" style={{ fontSize: 12, display: 'block' }}>密钥（Base32）</Typography.Text>
            <MobileCopyText text={mfa.secret} label="MFA 密钥" />
          </div>
        )}
        <Form form={mfaForm} layout="vertical" disabled={saving}>
          <Form.Item name="secret" label="提交的密钥" rules={[{ required: true }]}>
            <Input />
          </Form.Item>
          <Form.Item name="code" label="验证器当前验证码" rules={[{ required: true }, { len: 6, message: '6 位数字' }]}>
            <Input inputMode="numeric" maxLength={6} placeholder="6 位数字" />
          </Form.Item>
        </Form>
      </BottomSheet>

      <MobileConfirmSheet
        open={Boolean(deleting)}
        onClose={() => !saving && setDeleting(null)}
        onConfirm={() => void remove()}
        title={`删除账号 ${deleting?.username || ''}？`}
        danger
        loading={saving}
        confirmText="确认删除"
        warning="删除后该账号将立即失效且无法登录。"
      />
    </div>
  );
}
