import { Form, Input, Space } from 'antd';

const idRule = { pattern: /^[1-9]\d*$/, message: '请输入正整数' };

/** 保留十进制文本，避免大整数记录编号在浏览器内丢失精度。 */
export function ExportIdRangeFields() {
  return <Space align="start">
    <Form.Item name="min_id" label="起始记录 ID（含）" rules={[idRule]}>
      <Input inputMode="numeric" maxLength={20} placeholder="不限" />
    </Form.Item>
    <Form.Item name="max_id" label="结束记录 ID（含）" dependencies={['min_id']}
      rules={[idRule, ({ getFieldValue }) => ({
        async validator(_, end?: string) {
          const start: string | undefined = getFieldValue('min_id');
          if (start && end && idRule.pattern.test(start) && idRule.pattern.test(end) && BigInt(start) > BigInt(end)) {
            throw Error('结束编号不能小于起始编号');
          }
        },
      })]}>
      <Input inputMode="numeric" maxLength={20} placeholder="不限" />
    </Form.Item>
  </Space>;
}
