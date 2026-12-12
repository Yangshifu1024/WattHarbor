import { ReloadOutlined, SafetyCertificateOutlined } from '@ant-design/icons';
import { Alert, App, Button, Form, InputNumber, Spin, Switch, Typography } from 'antd';
import { useCallback, useEffect, useRef, useState } from 'react';
import { adminSession } from '../../api/client';
import { isAbortError } from '../../api/errorMessage';
import { centsToYuan, getInsuranceSettings, updateInsuranceSettings, yuanToCents } from '../../api/insurance';
import { LoadError } from '../../components/LoadError';
import { useAdminSession } from '../../context/AdminSessionContext';
import { holdsPermission } from '../../utils/adminPermissions';

const MAX_PAYOUT_YUAN = 1_000_000;

interface InsuranceFormValues {
  enabled: boolean;
  payout_yuan: number;
}

/**
 * 移动端充电安心保障全局配置：单列配置分组卡片 + 大触控开关 + 全宽保存按钮。
 */
export default function MobileInsuranceSettings() {
  const { message } = App.useApp();
  const { permissions } = useAdminSession();
  const canManage = holdsPermission(permissions, 'insurance.config.manage');
  const [form] = Form.useForm<InsuranceFormValues>();
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');
  const [updatedAt, setUpdatedAt] = useState('');
  const generation = useRef(0);
  const controllerRef = useRef<AbortController | null>(null);

  const load = useCallback(async () => {
    controllerRef.current?.abort();
    const controller = new AbortController();
    controllerRef.current = controller;
    const current = ++generation.current;
    const epoch = adminSession.epoch();
    setLoading(true);
    setError('');
    try {
      const data = await getInsuranceSettings(controller.signal);
      if (current !== generation.current || controller.signal.aborted || epoch !== adminSession.epoch()) return;
      form.setFieldsValue({
        enabled: !!data.enabled,
        payout_yuan: centsToYuan(data.payout_cents),
      });
      setUpdatedAt(data.updated_at ? new Date(data.updated_at).toLocaleString() : '');
    } catch (cause: unknown) {
      if (isAbortError(cause) || current !== generation.current || controller.signal.aborted) return;
      setError(cause instanceof Error ? cause.message : '充电保险配置读取失败');
    } finally {
      if (current === generation.current && !controller.signal.aborted) setLoading(false);
    }
  }, [form]);

  useEffect(() => {
    const controller = new AbortController();
    controllerRef.current = controller;
    const current = ++generation.current;
    const epoch = adminSession.epoch();
    void getInsuranceSettings(controller.signal)
      .then((data) => {
        if (current !== generation.current || controller.signal.aborted || epoch !== adminSession.epoch()) return;
        form.setFieldsValue({
          enabled: !!data.enabled,
          payout_yuan: centsToYuan(data.payout_cents),
        });
        setUpdatedAt(data.updated_at ? new Date(data.updated_at).toLocaleString() : '');
        setError('');
        setLoading(false);
      })
      .catch((cause: unknown) => {
        if (isAbortError(cause) || current !== generation.current || controller.signal.aborted) return;
        setError(cause instanceof Error ? cause.message : '充电保险配置读取失败');
        setLoading(false);
      });
    return () => {
      generation.current += 1;
      controller.abort();
    };
  }, [form]);

  const onSave = async () => {
    if (saving || !canManage) return;
    const epoch = adminSession.epoch();
    try {
      const values = await form.validateFields();
      const payoutCents = yuanToCents(values.payout_yuan);
      if (payoutCents == null || payoutCents <= 0 || payoutCents > MAX_PAYOUT_YUAN * 100) {
        message.error('最高保额须大于 0 元且不超过 1000000 元');
        return;
      }
      if (epoch !== adminSession.epoch()) {
        message.error('登录账号已变化，请刷新页面后重试');
        return;
      }
      setSaving(true);
      const updated = await updateInsuranceSettings({
        enabled: !!values.enabled,
        payout_cents: payoutCents,
      });
      if (epoch !== adminSession.epoch()) return;
      form.setFieldsValue({
        enabled: !!updated.enabled,
        payout_yuan: centsToYuan(updated.payout_cents),
      });
      setUpdatedAt(updated.updated_at ? new Date(updated.updated_at).toLocaleString() : '');
      message.success('充电保险配置已保存');
    } catch (cause: unknown) {
      if (cause && typeof cause === 'object' && 'errorFields' in cause) return;
      message.error(cause instanceof Error ? cause.message : '保存失败');
    } finally {
      setSaving(false);
    }
  };

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
      <div className="wh-mob-list-meta" style={{ marginBottom: 0 }}>
        <span className="wh-mob-tabular">{updatedAt ? `最近更新：${updatedAt}` : '全局保险策略'}</span>
        <Button type="text" size="small" icon={<ReloadOutlined />} loading={loading} onClick={() => void load()}>
          刷新
        </Button>
      </div>

      {error && <LoadError title="读取充电保险配置失败" detail={error} onRetry={() => void load()} />}

      {loading && !updatedAt && !error ? (
        <div className="wh-mob-card" style={{ textAlign: 'center', padding: 32 }}>
          <Spin />
        </div>
      ) : (
        <div className="wh-mob-card">
          <div className="wh-mob-card-top">
            <div className="wh-mob-card-title">
              <SafetyCertificateOutlined style={{ marginRight: 6, color: 'var(--admin-primary)' }} />
              充电安心保障全局配置
            </div>
          </div>
          <Alert
            type="info"
            showIcon
            style={{ marginBottom: 14 }}
            message="平台自营闭环说明"
            description="关闭全局开关后所有站点与套餐均停止随单保障；开启后站点可独立开关，已支付订单沿用下单时冻结的保费与最高保额。"
          />
          <Form form={form} layout="vertical" disabled={!canManage || saving}>
            <div
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                padding: '10px 12px',
                borderRadius: 10,
                background: 'var(--admin-surface-subtle)',
                marginBottom: 14,
              }}
            >
              <Typography.Text strong>启用全局充电安心保障</Typography.Text>
              <Form.Item name="enabled" valuePropName="checked" style={{ marginBottom: 0 }}>
                <Switch aria-label="启用全局充电安心保障" checkedChildren="开启" unCheckedChildren="关闭" />
              </Form.Item>
            </div>
            <Form.Item
              name="payout_yuan"
              label="最高保额（元）"
              rules={[
                { required: true, message: '请输入最高保额' },
                {
                  validator: async (_, value: number | null | undefined) => {
                    const cents = yuanToCents(value);
                    if (cents == null || cents <= 0 || cents > MAX_PAYOUT_YUAN * 100) {
                      throw new Error('最高保额须在 0.01 ～ 1000000.00 元之间');
                    }
                  },
                },
              ]}
              extra="保存后同步展示于用户扫码选档页。"
            >
              <InputNumber
                aria-label="最高保额（元）"
                min={0.01}
                max={MAX_PAYOUT_YUAN}
                precision={2}
                addonAfter="元"
                style={{ width: '100%' }}
              />
            </Form.Item>
            {canManage && (
              <Button
                type="primary"
                block
                loading={saving}
                style={{ minHeight: 44 }}
                onClick={() => void onSave()}
              >
                保存配置
              </Button>
            )}
          </Form>
        </div>
      )}
    </div>
  );
}
