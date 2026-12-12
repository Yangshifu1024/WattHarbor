import { useCallback, useEffect, useRef, useState } from 'react';
import { Alert, App, Button, Card, Form, InputNumber, Space, Spin, Switch, Typography } from 'antd';
import { ReloadOutlined, SafetyCertificateOutlined } from '@ant-design/icons';
import { adminSession } from '../api/client';
import { isAbortError } from '../api/errorMessage';
import { centsToYuan, getInsuranceSettings, updateInsuranceSettings, yuanToCents } from '../api/insurance';
import { LoadError } from '../components/LoadError';
import { useAdminSession } from '../context/AdminSessionContext';
import { holdsPermission } from '../utils/adminPermissions';

const MAX_PAYOUT_YUAN = 1_000_000;

interface InsuranceFormValues {
  enabled: boolean;
  payout_yuan: number;
}

export default function InsuranceSettingsPage() {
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
    void load();
    return () => {
      generation.current += 1;
      controllerRef.current?.abort();
    };
  }, [load]);

  const onSave = async () => {
    if (saving || !canManage) return;
    try {
      const values = await form.validateFields();
      const payoutCents = yuanToCents(values.payout_yuan);
      if (payoutCents == null || payoutCents <= 0 || payoutCents > MAX_PAYOUT_YUAN * 100) {
        message.error('最高保额须大于 0 元且不超过 1000000 元');
        return;
      }
      setSaving(true);
      const updated = await updateInsuranceSettings({
        enabled: !!values.enabled,
        payout_cents: payoutCents,
      });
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
    <div className="page-container">
      <Space style={{ marginBottom: 16 }} wrap>
        <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
          刷新
        </Button>
        {updatedAt && <Typography.Text type="secondary">最近更新：{updatedAt}</Typography.Text>}
      </Space>
      {error && <LoadError title="读取充电保险配置失败" detail={error} onRetry={() => void load()} />}
      {loading && !updatedAt && !error ? (
        <Card>
          <Spin />
        </Card>
      ) : (
        <Card
          title={
            <Space>
              <SafetyCertificateOutlined />
              <span>充电安心保障全局配置</span>
            </Space>
          }
        >
          <Alert
            type="info"
            showIcon
            style={{ marginBottom: 20 }}
            message="平台自营闭环说明"
            description="关闭全局开关后，所有站点与套餐均停止提供随单保障；开启后站点仍可在站点管理中单独开关。已下单支付的订单严格沿用下单瞬间冻结的保费与最高保额；所有理赔均由客服线下处理。"
          />
          <Form form={form} layout="vertical" style={{ maxWidth: 480 }} disabled={!canManage || saving}>
            <Form.Item name="enabled" label="启用全局充电安心保障" valuePropName="checked">
              <Switch aria-label="启用全局充电安心保障" checkedChildren="开启" unCheckedChildren="关闭" />
            </Form.Item>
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
              extra="保存后将同步展示在用户扫码选档页，下单成功后保额随订单永久冻结。"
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
              <Button type="primary" loading={saving} onClick={() => void onSave()}>
                保存配置
              </Button>
            )}
          </Form>
        </Card>
      )}
    </div>
  );
}
