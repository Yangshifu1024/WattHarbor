import { Alert, Collapse, Form, Input, InputNumber, Select, Switch, Tag, Typography, type FormInstance } from 'antd';
import { LockOutlined } from '@ant-design/icons';
import { useMemo } from 'react';
import { RUN_MODE_OPTIONS, type DeviceConfigDiffItem, type DeviceConfigFormValues } from '../utils/deviceConfig';

export type DeviceConfigSectionKey = 'basic' | 'local_consume' | 'tiers' | 'heartbeat';

export const ALL_DEVICE_CONFIG_SECTIONS: DeviceConfigSectionKey[] = ['basic', 'local_consume', 'tiers', 'heartbeat'];

const TIER_INDEXES = [0, 1, 2, 3, 4] as const;

export function resolveDeviceConfigFieldSection(namePath: ReadonlyArray<string | number>): DeviceConfigSectionKey {
  const root = String(namePath[0] ?? '');
  if (root === 'local_coin_quantity' || root === 'local_card_quantity' || root === 'card_deduct_yuan' || root === 'card_refund') {
    return 'local_consume';
  }
  if (root === 'tier_watts' || root === 'tier_ratio_percent') {
    return 'tiers';
  }
  if (root === 'idle_heartbeat_seconds' || root === 'charging_heartbeat_seconds') {
    return 'heartbeat';
  }
  return 'basic';
}

export function extractFirstFormError(cause: unknown): {
  section: DeviceConfigSectionKey;
  message: string;
} | null {
  if (!cause || typeof cause !== 'object' || !('errorFields' in cause)) return null;
  const raw = (cause as { errorFields?: Array<{ name?: Array<string | number>; errors?: string[] }> }).errorFields;
  if (!Array.isArray(raw) || raw.length === 0) return null;
  const first = raw[0];
  return {
    section: resolveDeviceConfigFieldSection(first?.name || []),
    message: first?.errors?.[0] || '请检查表单填写项',
  };
}

function NumericPasswordInput({
  id,
  value,
  onChange,
  disabled,
}: {
  id?: string;
  value?: number;
  onChange?: (val: number | undefined) => void;
  disabled?: boolean;
}) {
  const text = value === undefined || value === null || Number.isNaN(value) ? '' : String(value);
  return (
    <Input.Password
      id={id}
      inputMode="numeric"
      maxLength={5}
      disabled={disabled}
      placeholder="0 至 65535，默认 8888"
      value={text}
      onChange={(e) => {
        const digits = e.target.value.replace(/\D+/g, '').slice(0, 5);
        onChange?.(digits === '' ? undefined : Number(digits));
      }}
    />
  );
}

export function DeviceConfigFormFields({
  form,
  disabled = false,
  compact = false,
  activeSection = 'all',
  expandedKeys,
  onExpandedKeysChange,
  diffs = [],
}: {
  form: FormInstance<DeviceConfigFormValues>;
  disabled?: boolean;
  compact?: boolean;
  activeSection?: DeviceConfigSectionKey | 'all';
  expandedKeys?: DeviceConfigSectionKey[];
  onExpandedKeysChange?: (keys: DeviceConfigSectionKey[]) => void;
  diffs?: DeviceConfigDiffItem[];
}) {
  const runMode = Form.useWatch('run_mode', form);
  const tempGuardEnabled = Form.useWatch('temp_guard_enabled', form);
  const isEnergyMode = runMode === 3 || runMode === 4;
  const qtyUnitLabel = isEnergyMode ? '0.01 kWh' : '分钟';

  const diffMap = useMemo(() => new Map(diffs.map((item) => [item.key, item])), [diffs]);
  const diffExtra = (key: string, base?: string) => {
    const d = diffMap.get(key);
    if (!d) return base;
    const hint = `实机当前值：${d.reportedText}`;
    return base ? `${base}（${hint}）` : hint;
  };

  const basicBody = (
    <div style={{ display: 'grid', gridTemplateColumns: compact ? '1fr' : 'repeat(2, minmax(0, 1fr))', gap: '0 16px' }}>
      <Form.Item
        name="run_mode"
        label="设备运行模式"
        extra={diffExtra('run_mode')}
        rules={[{ required: true, message: '请选择设备运行模式' }]}
      >
        <Select options={RUN_MODE_OPTIONS.map((opt) => ({ value: opt.value, label: opt.label }))} disabled={disabled} />
      </Form.Item>
      <Form.Item
        name="volume"
        label="喇叭音量（0–8）"
        extra={diffExtra('volume', '0 表示关闭喇叭')}
        rules={[{ required: true, message: '请输入音量' }]}
      >
        <InputNumber min={0} max={8} precision={0} style={{ width: '100%' }} disabled={disabled} />
      </Form.Item>
      <Form.Item
        name="stop_when_full"
        label="充满自停"
        valuePropName="checked"
        extra={diffExtra('stop_when_full')}
      >
        <Switch checkedChildren="开启" unCheckedChildren="关闭" disabled={disabled} />
      </Form.Item>
      <Form.Item
        name="float_watts"
        label="浮充判断功率（W）"
        extra={diffExtra('float_deci_watts', '1.0 至 50.0 W，精度 0.1 W')}
        rules={[{ required: true, message: '请输入浮充功率' }]}
      >
        <InputNumber min={1} max={50} step={0.1} precision={1} style={{ width: '100%' }} disabled={disabled} />
      </Form.Item>
      <Form.Item
        name="float_seconds"
        label="浮充持续时间（秒）"
        extra={diffExtra('float_seconds', '120 至 10800 秒')}
        rules={[{ required: true, message: '请输入浮充时间' }]}
      >
        <InputNumber min={120} max={10800} precision={0} style={{ width: '100%' }} disabled={disabled} />
      </Form.Item>
      <Form.Item
        name="remove_seconds"
        label="拔除检测时间（秒）"
        extra={diffExtra('remove_seconds', '5 至 3600 秒')}
        rules={[{ required: true, message: '请输入拔除检测时间' }]}
      >
        <InputNumber min={5} max={3600} precision={0} style={{ width: '100%' }} disabled={disabled} />
      </Form.Item>
      <Form.Item
        name="remove_power_watts"
        label="移除检测功率（W，0xE0）"
        extra={diffExtra('remove_power_deciwatts', '0.0 至 999.9 W（0.1 W 精度）')}
        rules={[{ required: true, message: '请输入移除检测功率' }]}
      >
        <InputNumber min={0} max={999.9} step={0.1} precision={1} style={{ width: '100%' }} disabled={disabled} />
      </Form.Item>
      <Form.Item
        name="password"
        label="分体板密码"
        extra={diffExtra('password', '0 至 65535，默认 8888；审计日志脱敏')}
        rules={[
          { required: true, message: '请输入分体板密码' },
          {
            validator: (_, val?: number) =>
              val === undefined || (Number.isInteger(val) && val >= 0 && val <= 65535)
                ? Promise.resolve()
                : Promise.reject(new Error('分体板密码必须为 0 至 65535 整数')),
          },
        ]}
      >
        <NumericPasswordInput disabled={disabled} />
      </Form.Item>
      <Form.Item
        name="temp_guard_enabled"
        label="高温保护开关"
        valuePropName="checked"
        extra={diffExtra('temperature_guard')}
      >
        <Switch checkedChildren="开启保护" unCheckedChildren="关闭" disabled={disabled} />
      </Form.Item>
      {tempGuardEnabled && (
        <Form.Item
          name="temp_guard_celsius"
          label="温度保护阈值（°C）"
          extra="50 至 100 °C"
          rules={[{ required: true, message: '请输入温度保护阈值' }]}
        >
          <InputNumber min={50} max={100} precision={0} style={{ width: '100%' }} disabled={disabled} />
        </Form.Item>
      )}
    </div>
  );

  const localConsumeBody = (
    <div style={{ display: 'grid', gridTemplateColumns: compact ? '1fr' : 'repeat(2, minmax(0, 1fr))', gap: '0 16px' }}>
      <Form.Item
        name="local_coin_quantity"
        label={`投币一次${isEnergyMode ? '电量' : '时长'}（${qtyUnitLabel}）`}
        extra={diffExtra('local_coin_quantity', `0 至 999 ${qtyUnitLabel}`)}
        rules={[{ required: true, message: '请输入投币参数' }]}
      >
        <InputNumber min={0} max={999} precision={0} style={{ width: '100%' }} disabled={disabled} />
      </Form.Item>
      <Form.Item
        name="local_card_quantity"
        label={`离线刷卡一次${isEnergyMode ? '电量' : '时长'}（${qtyUnitLabel}）`}
        extra={diffExtra('local_card_quantity', `0 至 999 ${qtyUnitLabel}`)}
        rules={[{ required: true, message: '请输入刷卡参数' }]}
      >
        <InputNumber min={0} max={999} precision={0} style={{ width: '100%' }} disabled={disabled} />
      </Form.Item>
      <Form.Item
        name="card_deduct_yuan"
        label="刷卡扣费金额（元）"
        extra={diffExtra('card_deduct_deci_yuan', '0.0 至 25.0 元，步进 0.1 元')}
        rules={[{ required: true, message: '请输入刷卡扣费金额' }]}
      >
        <InputNumber min={0} max={25} step={0.1} precision={1} style={{ width: '100%' }} disabled={disabled} />
      </Form.Item>
      <Form.Item
        name="card_refund"
        label="刷卡退费开关"
        valuePropName="checked"
        extra={diffExtra('card_refund')}
      >
        <Switch checkedChildren="退费" unCheckedChildren="不退费" disabled={disabled} />
      </Form.Item>
    </div>
  );

  const tiersBody = (
    <div>
      <Typography.Text type="secondary" style={{ display: 'block', marginBottom: 10, fontSize: 12 }}>
        五档功率必须递增（0 表示禁用该档，0.1 W 精度，上限 999.0 W）；第 1 档比例协议锁定 100%。
      </Typography.Text>
      {TIER_INDEXES.map((idx) => {
        const diff = diffMap.get(`tier_${idx + 1}`);
        return (
          <div
            key={idx}
            style={{
              display: 'grid',
              gridTemplateColumns: compact ? '1fr 1fr' : '110px 1fr 1fr',
              gap: 8,
              alignItems: 'start',
              marginBottom: diff ? 4 : 0,
            }}
          >
            {!compact && (
              <div style={{ paddingTop: 6, fontWeight: 500 }}>第 {idx + 1} 档</div>
            )}
            <Form.Item
              name={['tier_watts', idx]}
              label={compact ? `第 ${idx + 1} 档功率(W)` : undefined}
              rules={[{ required: true, message: `请输入第 ${idx + 1} 档功率` }]}
            >
              <InputNumber min={0} max={999} step={0.1} precision={1} style={{ width: '100%' }} placeholder="功率(W)" disabled={disabled} />
            </Form.Item>
            <Form.Item
              name={['tier_ratio_percent', idx]}
              label={compact ? `第 ${idx + 1} 档比例(%)` : undefined}
              rules={[{ required: true, message: `请输入第 ${idx + 1} 档比例` }]}
              extra={diff ? `实机：${diff.reportedText}` : undefined}
            >
              <InputNumber min={1} max={100} precision={0} style={{ width: '100%' }} placeholder="比例(%)" disabled={disabled || idx === 0} />
            </Form.Item>
          </div>
        );
      })}
    </div>
  );

  const heartbeatBody = (
    <div>
      <div style={{ display: 'grid', gridTemplateColumns: compact ? '1fr' : 'repeat(2, minmax(0, 1fr))', gap: '0 16px' }}>
        <Form.Item
          name="idle_heartbeat_seconds"
          label="空闲心跳间隔（秒，0xA6）"
          extra="建议 60 秒；允许范围 10 至 300 秒"
          rules={[{ required: true, message: '请输入空闲心跳间隔' }]}
        >
          <InputNumber min={10} max={300} precision={0} style={{ width: '100%' }} disabled={disabled} />
        </Form.Item>
        <Form.Item
          name="charging_heartbeat_seconds"
          label="充电中心跳间隔（秒，0xA6）"
          extra="建议 15 秒；允许范围 5 至 60 秒，且不大于空闲间隔"
          rules={[{ required: true, message: '请输入充电中心跳间隔' }]}
        >
          <InputNumber min={5} max={60} precision={0} style={{ width: '100%' }} disabled={disabled} />
        </Form.Item>
      </div>
      <Form.Item label="心跳端口状态上传开关" style={{ marginBottom: 0 }}>
        <Input
          readOnly
          disabled
          prefix={<LockOutlined />}
          value="已强制开启（保障功率曲线采样与平台计费证据）"
          suffix={<Tag color="blue">只读锁定</Tag>}
        />
      </Form.Item>
      <Alert
        type="info"
        showIcon
        style={{ marginTop: 8 }}
        message="Gateway 将在空闲与充电状态切换时按上述周期自动下发 0xA6。"
      />
    </div>
  );

  if (activeSection !== 'all') {
    return (
      <>
        <div style={{ display: activeSection === 'basic' ? 'block' : 'none' }}>{basicBody}</div>
        <div style={{ display: activeSection === 'local_consume' ? 'block' : 'none' }}>{localConsumeBody}</div>
        <div style={{ display: activeSection === 'tiers' ? 'block' : 'none' }}>{tiersBody}</div>
        <div style={{ display: activeSection === 'heartbeat' ? 'block' : 'none' }}>{heartbeatBody}</div>
      </>
    );
  }

  return (
    <Collapse
      {...(expandedKeys !== undefined
        ? {
            activeKey: expandedKeys,
            onChange: (keys) => onExpandedKeysChange?.((Array.isArray(keys) ? keys : [keys]) as DeviceConfigSectionKey[]),
          }
        : { defaultActiveKey: ALL_DEVICE_CONFIG_SECTIONS })}
      items={[
        { key: 'basic', label: '基础与安全保护（音量 / 浮充 / 拔除 / 移除功率 / 温保）', children: basicBody },
        { key: 'local_consume', label: '本地消费（投币 / 离线刷卡与退费）', children: localConsumeBody },
        { key: 'tiers', label: '五档功率与分档比例（33 字节标准五档）', children: tiersBody },
        { key: 'heartbeat', label: '心跳周期（0xA6 空闲 / 充电双周期）', children: heartbeatBody },
      ]}
    />
  );
}
