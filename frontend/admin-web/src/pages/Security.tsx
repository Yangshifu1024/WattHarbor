import { Alert, App, Button, Card, Form, Input, QRCode, Space, Spin, Tag, Typography } from 'antd';
import axios from 'axios';
import { useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { adminSession, apiGet, apiPost } from '../api/client';
import { ADMIN_SESSION_EVENT, type SessionProfile } from '../api/session';
import { LoadError } from '../components/LoadError';

type Enrollment = { enrollment_id: string; secret: string; otpauth_uri: string; expires_in: number };
type MFAResult = { mfa_enabled: boolean; sessions_revoked: boolean };
type ChangePasswordResult = { changed: boolean; sessions_revoked: boolean };
type Action = 'enrol' | 'confirm' | 'disable';

const codeRules = [{ required: true, message: '请输入验证器中的动态码' }, { pattern: /^\d{6}$/, message: '请输入 6 位数字动态码' }];
const passwordRules = [{ required: true, message: '请输入当前密码' }];

/** 计算字符串 UTF-8 字节长度，对齐后端 bcrypt 的 12–72 字节校验。 */
function utf8ByteLength(value: string): number {
  return new TextEncoder().encode(value).length;
}

/** 提取可读异常消息；兼容跨上下文 Error 对象。 */
function errorMessage(cause: unknown, fallback = '账号安全设置失败，请稍后重试'): string {
  if (cause instanceof Error && cause.message) return cause.message;
  if (cause && typeof cause === 'object' && 'message' in cause) {
    const text = (cause as { message?: unknown }).message;
    if (typeof text === 'string' && text) return text;
  }
  return fallback;
}

/**
 * 管理员个人账号安全设置页。
 * 包含两项互斥且成功即失效全部会话的自保操作：自助修改密码与双因素认证（MFA）。
 */
export default function SecurityPage() {
  const { message } = App.useApp();
  const navigate = useNavigate();
  const [profile, setProfile] = useState<SessionProfile | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState('');
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);
  const [passwordError, setPasswordError] = useState('');
  const [passwordSaving, setPasswordSaving] = useState(false);
  const [pending, setPending] = useState<Enrollment>();
  const [form] = Form.useForm<{ password: string; code: string }>();
  const [passwordForm] = Form.useForm<{ old_password: string; new_password: string; confirm_password: string }>();
  const sessionEpoch = useRef(adminSession.epoch());
  const generation = useRef(0);
  const submitting = useRef(false);

  const currentRequest = (current: number) => current === generation.current && sessionEpoch.current === adminSession.epoch();
  const load = async () => {
    const current = ++generation.current;
    setLoading(true); setLoadError(''); setError(''); setPasswordError('');
    try {
      const result = await apiGet<SessionProfile>('/api/v1/admin/auth/me');
      if (!currentRequest(current)) return;
      if (typeof result?.mfa_enabled !== 'boolean') throw new Error('账号安全状态不完整，请重新读取');
      setProfile(result);
      if (result.mfa_enabled) { setPending(undefined); form.resetFields(); }
    } catch (cause: unknown) {
      if (currentRequest(current)) { setProfile(null); setLoadError(errorMessage(cause)); }
    } finally {
      if (currentRequest(current)) setLoading(false);
    }
  };

  useEffect(() => {
    void load();
    const invalidate = () => {
      if (sessionEpoch.current !== adminSession.epoch()) {
        generation.current++; setProfile(null); setPending(undefined); setLoading(false);
        setSaving(false); setPasswordSaving(false); setError(''); setPasswordError('');
        form.resetFields();
        passwordForm.resetFields();
        setLoadError('登录账号已变化，请重新打开账号安全页面');
      }
    };
    window.addEventListener(ADMIN_SESSION_EVENT, invalidate);
    window.addEventListener('storage', invalidate);
    return () => {
      generation.current++;
      window.removeEventListener(ADMIN_SESSION_EVENT, invalidate);
      window.removeEventListener('storage', invalidate);
    };
  }, []);

  /** 提交自助修改密码请求；成功后清理全部本地会话凭证并跳转登录页。 */
  const submitPassword = async () => {
    if (submitting.current || loading || !profile || sessionEpoch.current !== adminSession.epoch()) return;
    const current = generation.current;
    submitting.current = true; setPasswordSaving(true); setPasswordError('');
    try {
      const values = await passwordForm.validateFields();
      if (!currentRequest(current)) return;
      const result = await apiPost<ChangePasswordResult>('/api/v1/admin/auth/change-password', {
        old_password: values.old_password,
        new_password: values.new_password,
      });
      if (!currentRequest(current)) return;
      if (!result?.changed || !result?.sessions_revoked) {
        throw new Error('密码修改结果未确认，请刷新登录状态后再试');
      }
      passwordForm.resetFields();
      message.success('密码已修改，所有登录会话已失效，请使用新密码重新登录');
      if (await adminSession.clear(sessionEpoch.current)) navigate('/login', { replace: true });
    } catch (cause: unknown) {
      if (!currentRequest(current) || (cause && typeof cause === 'object' && 'errorFields' in cause)) return;
      setPasswordError(errorMessage(cause, '修改密码失败，请稍后重试'));
    } finally {
      submitting.current = false;
      if (currentRequest(current)) setPasswordSaving(false);
    }
  };

  const submit = async (action: Action) => {
    if (submitting.current || loading || !profile || sessionEpoch.current !== adminSession.epoch()) return;
    const current = generation.current;
    submitting.current = true; setSaving(true); setError('');
    try {
      let body: { action: Action; password?: string; code?: string; enrollment_id?: string };
      if (action === 'enrol') {
        const values = await form.validateFields();
        body = { action, password: values.password };
      } else if (action === 'confirm') {
        if (!pending) return;
        const values = await form.validateFields();
        body = { action, enrollment_id: pending.enrollment_id, code: values.code };
      } else {
        const values = await form.validateFields();
        body = { action, password: values.password, code: values.code };
      }
      if (!currentRequest(current)) return;
      if (action === 'enrol') {
        const result = await apiPost<Enrollment>('/api/v1/admin/auth/mfa-settings', body);
        if (!currentRequest(current)) return;
        if (!result?.enrollment_id || !result.secret || !result.otpauth_uri || !Number.isFinite(result.expires_in) || result.expires_in <= 0) {
          throw new Error('绑定信息不完整，请重新开始');
        }
        setPending(result); form.resetFields();
      } else {
        const result = await apiPost<MFAResult>('/api/v1/admin/auth/mfa-settings', body);
        if (!currentRequest(current)) return;
        if (!result?.sessions_revoked || result.mfa_enabled !== (action === 'confirm')) {
          throw new Error('账号安全设置结果未确认，请重新读取状态');
        }
        setPending(undefined); form.resetFields();
        message.success(action === 'confirm' ? '双因素认证已启用，请等待验证器显示新的验证码后重新登录' : '双因素认证已关闭，请重新登录');
        if (await adminSession.clear(sessionEpoch.current)) navigate('/login', { replace: true });
      }
    } catch (cause: unknown) {
      if (!currentRequest(current) || (cause && typeof cause === 'object' && 'errorFields' in cause)) return;
      if (axios.isAxiosError(cause) && cause.response?.status === 409 && action === 'confirm') {
        setPending(undefined); form.resetFields();
        setError('绑定已过期、被替换或账号状态已变化，请重新读取状态后开始绑定。');
      } else setError(errorMessage(cause));
    } finally {
      submitting.current = false;
      if (currentRequest(current)) setSaving(false);
    }
  };

  const busy = saving || passwordSaving || loading;

  return <div className="page-container">
    {loading && <Spin />}
    {loadError && <LoadError title="账号安全状态读取失败" detail={loadError} onRetry={() => void load()} />}
    {profile && <Space direction="vertical" size="large" style={{ width: '100%', maxWidth: 560 }}>
      <Card title="修改密码">
        <Form form={passwordForm} name="self_change_password" layout="vertical" disabled={busy}
          onFinish={() => void submitPassword()}>
          <Space direction="vertical" size="middle" style={{ width: '100%' }}>
            <Typography.Text type="secondary">
              修改密码后当前账号的所有登录会话将立即失效，需使用新密码重新登录。新密码须与旧密码不同，且长度为 12–72 字节（至少 12 个字符）。
            </Typography.Text>
            {passwordError && <Alert type="error" showIcon message="修改密码未完成" description={passwordError} />}
            <div style={{ width: '100%' }}>
              <Form.Item name="old_password" label="当前密码"
                rules={[...passwordRules, { max: 72, message: '密码不能超过 72 个字符' }]}>
                <Input.Password autoComplete="current-password" maxLength={72} />
              </Form.Item>
              <Form.Item name="new_password" label="新密码" dependencies={['old_password']} rules={[
                { required: true, message: '请输入新密码' },
                {
                  validator: async (_, value: string | undefined) => {
                    if (!value) return;
                    const chars = Array.from(value).length;
                    const bytes = utf8ByteLength(value);
                    if (chars < 12 || bytes < 12 || bytes > 72) {
                      throw new Error('新密码须至少 12 个字符，且 UTF-8 编码长度为 12–72 字节');
                    }
                    if (value === passwordForm.getFieldValue('old_password')) {
                      throw new Error('新密码不能与当前密码相同');
                    }
                  },
                },
              ]}>
                <Input.Password autoComplete="new-password" maxLength={72} />
              </Form.Item>
              <Form.Item name="confirm_password" label="确认新密码" dependencies={['new_password']} rules={[
                { required: true, message: '请再次输入新密码' },
                {
                  validator: async (_, value: string | undefined) => {
                    if (value && value !== passwordForm.getFieldValue('new_password')) {
                      throw new Error('两次输入的新密码不一致');
                    }
                  },
                },
              ]}>
                <Input.Password autoComplete="new-password" maxLength={72} />
              </Form.Item>
              <Button type="primary" htmlType="submit" loading={passwordSaving}>修改密码</Button>
            </div>
          </Space>
        </Form>
      </Card>

      <Card title={<Space><Typography.Text strong>双因素认证（MFA）</Typography.Text><Tag>{profile.mfa_enabled ? '已启用' : '未启用'}</Tag></Space>}>
        <Form form={form} name="self_mfa_settings" layout="vertical" disabled={busy}
          onFinish={() => void submit(profile?.mfa_enabled ? 'disable' : pending ? 'confirm' : 'enrol')}>
          <Space direction="vertical" size="middle" style={{ width: '100%' }}>
            <Typography.Text type="secondary">启用后登录需输入密码和验证器动态码。启用确认会消费本次验证码，请等待验证器显示新的验证码后重新登录。</Typography.Text>
            {error && <Alert type="error" showIcon message="设置未完成" description={error}
              action={<Button size="small" disabled={saving || passwordSaving} onClick={() => void load()}>重新读取</Button>} />}
            {profile.mfa_enabled ? <div style={{ width: '100%' }}>
              <Form.Item name="password" label="当前密码" rules={passwordRules}><Input.Password autoComplete="current-password" maxLength={72} /></Form.Item>
              <Form.Item name="code" label="验证器动态码" rules={codeRules} normalize={(value: string) => value.trim()}>
                <Input inputMode="numeric" autoComplete="one-time-code" maxLength={6} placeholder="6 位数字" />
              </Form.Item>
              <Button htmlType="submit" danger loading={saving}>关闭双因素认证</Button>
            </div> : pending ? <>
              <Typography.Text>使用验证器扫描二维码，或手动输入密钥。绑定信息有效 {Math.ceil(pending.expires_in / 60)} 分钟。</Typography.Text>
              <QRCode value={pending.otpauth_uri} />
              <Space direction="vertical" style={{ width: '100%' }}>
                <Typography.Text strong>密钥</Typography.Text><Typography.Text copyable>{pending.secret}</Typography.Text>
                <Typography.Text strong>导入链接</Typography.Text><Typography.Paragraph copyable ellipsis={{ rows: 2, expandable: true }}>{pending.otpauth_uri}</Typography.Paragraph>
              </Space>
              <div style={{ width: '100%' }}>
                <Form.Item name="code" label="验证器动态码" rules={codeRules} normalize={(value: string) => value.trim()}>
                  <Input inputMode="numeric" autoComplete="one-time-code" maxLength={6} placeholder="输入验证器中的 6 位数字" />
                </Form.Item>
                <Space><Button type="primary" htmlType="submit" loading={saving}>确认启用</Button>
                  <Button disabled={saving || passwordSaving} onClick={() => { setPending(undefined); form.resetFields(); setError(''); }}>重新开始</Button></Space>
              </div>
            </> : <div style={{ width: '100%' }}>
              <Form.Item name="password" label="当前密码" rules={passwordRules}><Input.Password autoComplete="current-password" maxLength={72} /></Form.Item>
              <Button type="primary" htmlType="submit" loading={saving}>开始绑定验证器</Button>
            </div>}
          </Space>
        </Form>
      </Card>
    </Space>}
  </div>;
}
