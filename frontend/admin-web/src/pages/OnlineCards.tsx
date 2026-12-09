import { useTablePagination } from '../utils/tablePagination';
import { useCallback, useEffect, useRef, useState } from 'react';
import { Alert, App, Button, Form, Input, Modal, Select, Space, Table, Tag } from 'antd';
import { adminSession } from '../api/client';
import { errorText, isAbortError, isFormValidationError } from '../api/errorMessage';
import { bindOnlineCard, listOnlineCards, updateOnlineCardStatus, type OnlineCardItem as Card } from '../api/onlineCards';
import { isChargeUserID } from '../utils/chargeUserID';

const labels: Record<string, string> = {
  active: '正常',
  lost: '挂失',
  disabled: '禁用',
  unbound: '已解绑',
};

export default function OnlineCards() {
  const { message } = App.useApp();
  const [rows, setRows] = useState<Card[]>([]);
  const [total, setTotal] = useState(0);
  const { pagination, tablePagination, setPagination } = useTablePagination();
  const [statusFilter, setStatusFilter] = useState('');
  const [cardNoInput, setCardNoInput] = useState('');
  const [cardNo, setCardNo] = useState('');
  const [userIdInput, setUserIdInput] = useState('');
  const [userIdFilter, setUserIdFilter] = useState('');
  const [reload, setReload] = useState(0);
  const [loading, setLoading] = useState(false);
  const [permissions, setPermissions] = useState<string[]>([]);
  const [error, setError] = useState('');
  const [formError, setFormError] = useState('');
  const [busy, setBusy] = useState(false);
  const [open, setOpen] = useState(false);
  const [selected, setSelected] = useState<Card>();
  const [form] = Form.useForm<{
    card_no?: string;
    user_id?: string;
    status?: string;
    reason: string;
  }>();
  const generation = useRef(0);
  const session = useRef<string | null>(null);
  // busy 要等下一次渲染才挡住按钮。flight 在进入保存时同步占用，避免连点发出两次写入。
  const flight = useRef(false);

  const load = useCallback(async (signal?: AbortSignal) => {
    const current = ++generation.current;
    setLoading(true);
    try {
      const data = await listOnlineCards(
        {
          page: pagination.page,
          page_size: pagination.page_size,
          ...(statusFilter ? { status: statusFilter } : {}),
          ...(cardNo ? { card_no: cardNo } : {}),
          ...(userIdFilter ? { user_id: userIdFilter } : {}),
        },
        signal,
      );
      if (current === generation.current && !signal?.aborted) {
        setRows(data.items || []);
        setTotal(data.total || 0);
        setPermissions(data.permissions || []);
        setError('');
      }
    } catch (cause: unknown) {
      if (isAbortError(cause) || signal?.aborted) return;
      if (current === generation.current) {
        setError(cause instanceof Error ? cause.message : '在线卡读取失败');
      }
    } finally {
      if (current === generation.current && !signal?.aborted) setLoading(false);
    }
  }, [pagination, statusFilter, cardNo, userIdFilter]);

  useEffect(() => {
    const controller = new AbortController();
    void load(controller.signal);
    return () => {
      generation.current++;
      controller.abort();
    };
  }, [load, reload]);

  function edit(card?: Card) {
    setSelected(card);
    session.current = adminSession.epoch();
    setFormError('');
    form.resetFields();
    form.setFieldsValue(card ? { status: card.status } : {});
    setOpen(true);
  }

  async function save() {
    if (flight.current) return;
    flight.current = true;
    setBusy(true);
    setFormError('');
    try {
      const values = await form.validateFields();
      if (session.current !== adminSession.epoch()) throw new Error('账号已变化，请重新打开');
      if (selected) {
        await updateOnlineCardStatus(selected.id, values);
      } else {
        await bindOnlineCard(values);
      }
      message.success('卡信息已保存');
      setOpen(false);
      await load();
    } catch (cause: unknown) {
      // 校验失败留在表单上。保存失败写在弹窗内，避免被遮罩挡住。
      if (!isFormValidationError(cause)) setFormError(errorText(cause, '保存失败'));
    } finally {
      flight.current = false;
      setBusy(false);
    }
  }

  return (
    <div className="page-container">
      <Alert
        type="info"
        message="在线卡绑定用户钱包；一个用户可绑定多张卡。解绑只解除绑定，余额仍属于原用户。"
      />
      <Space style={{ margin: '16px 0' }} wrap>
        {permissions.includes('online_card.manage') && (
          <Button type="primary" onClick={() => edit()}>
            核验并绑定卡
          </Button>
        )}
        <Select
          allowClear
          placeholder="全部状态"
          style={{ width: 120 }}
          value={statusFilter || undefined}
          onChange={(v) => { setStatusFilter(v || ''); setPagination((p) => ({ ...p, page: 1 })); }}
          options={Object.entries(labels).map(([value, label]) => ({ value, label }))}
        />
        <Input.Search
          allowClear
          placeholder="卡号关键词"
          style={{ width: 200 }}
          maxLength={64}
          value={cardNoInput}
          onChange={(e) => {
            const val = e.target.value;
            setCardNoInput(val);
            if (!val) { setCardNo(''); setPagination((p) => ({ ...p, page: 1 })); }
          }}
          onSearch={(val) => { setCardNo(val.trim()); setPagination((p) => ({ ...p, page: 1 })); }}
        />
        <Input.Search
          allowClear
          placeholder="用户 ID"
          style={{ width: 180 }}
          inputMode="numeric"
          value={userIdInput}
          onChange={(e) => {
            const val = e.target.value;
            setUserIdInput(val);
            if (!val) { setUserIdFilter(''); setPagination((p) => ({ ...p, page: 1 })); }
          }}
          onSearch={(val) => {
            const trimmed = val.trim();
            if (trimmed && !isChargeUserID(trimmed)) {
              message.warning('用户 ID 须为纯数字');
              return;
            }
            setUserIdFilter(trimmed);
            setPagination((p) => ({ ...p, page: 1 }));
          }}
        />
        <Button onClick={() => setReload((n) => n + 1)} loading={loading}>刷新</Button>
      </Space>
      {error && <Alert type="error" message={error} />}
      <Table
        pagination={{ ...tablePagination, total, showTotal: (t) => `共 ${t} 条` }}
        loading={loading}
        size="middle"
        rowKey="id"
        dataSource={rows}
        columns={[
          { title: '卡号', dataIndex: 'card_no' },
          { title: '用户 ID', dataIndex: 'user_id' },
          { title: '状态', render: (_: unknown, row: Card) => <Tag>{labels[row.status]}</Tag> },
          {
            title: '操作',
            render: (_: unknown, row: Card) =>
              permissions.includes('online_card.manage') && row.status !== 'unbound' ? (
                <Button onClick={() => edit(row)}>修改状态</Button>
              ) : null,
          },
        ]}
      />
      <Modal
        title={selected ? '修改在线卡状态' : '核验并绑定在线卡'}
        open={open}
        confirmLoading={busy}
        onOk={() => void save()}
        onCancel={() => {
          if (!flight.current) setOpen(false);
        }}
        closable={!busy}
        maskClosable={!busy}
        keyboard={!busy}
        cancelButtonProps={{ disabled: busy }}
      >
        {formError && (
          <Alert type="error" showIcon message={formError} style={{ marginBottom: 12 }} />
        )}
        <Form form={form} layout="vertical">
          {selected ? (
            <>
              <p>
                {selected.card_no} · 用户 {selected.user_id}
              </p>
              <Form.Item name="status" label="状态" rules={[{ required: true }]}>
                <Select
                  options={Object.entries(labels).map(([value, label]) => ({ value, label }))}
                />
              </Form.Item>
            </>
          ) : (
            <>
              <Form.Item
                name="card_no"
                label="卡号"
                rules={[{ required: true, whitespace: true, max: 64 }]}
              >
                <Input />
              </Form.Item>
              <Form.Item
                name="user_id"
                label="用户 ID"
                normalize={(value: string) => value.trim()}
                rules={[
                  { required: true, message: '请输入用户 ID' },
                  {
                    validator: (_: unknown, value?: string) =>
                      !value || isChargeUserID(value)
                        ? Promise.resolve()
                        : Promise.reject(new Error('请输入有效的纯数字用户 ID')),
                  },
                ]}
              >
                <Input inputMode="numeric" placeholder="完整用户 ID" />
              </Form.Item>
            </>
          )}
          <Form.Item
            name="reason"
            label="核验 / 处理依据"
            rules={[{ required: true, whitespace: true, max: 500 }]}
          >
            <Input.TextArea rows={3} />
          </Form.Item>
        </Form>
      </Modal>
    </div>
  );
}
