import { PlusOutlined } from '@ant-design/icons';
import { Alert, App, Button, Form, Input, Select, Tag } from 'antd';
import { useCallback, useRef, useState } from 'react';
import { adminSession } from '../../api/client';
import { errorText, isFormValidationError } from '../../api/errorMessage';
import {
  bindOnlineCard,
  listOnlineCards,
  updateOnlineCardStatus,
  type OnlineCardItem,
} from '../../api/onlineCards';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import { isChargeUserID } from '../../utils/chargeUserID';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';

const labels: Record<string, string> = {
  active: '正常',
  lost: '挂失',
  disabled: '禁用',
  unbound: '已解绑',
};

const statusColor: Record<string, string> = {
  active: 'green',
  lost: 'orange',
  disabled: 'red',
  unbound: 'default',
};

/**
 * 移动端在线卡管理：
 * 状态快筛 + 卡号/大整数用户 ID 一键复制 + 底部 Sheet 核验绑定/修改状态（含同步锁防连点与 Sheet 内错提示）。
 */
export default function MobileOnlineCards() {
  const { message } = App.useApp();
  const [statusFilter, setStatusFilter] = useState('');
  const [cardNoInput, setCardNoInput] = useState('');
  const [cardNo, setCardNo] = useState('');
  const [userIdFilter, setUserIdFilter] = useState('');
  const [filterOpen, setFilterOpen] = useState(false);
  const [permissions, setPermissions] = useState<string[]>([]);
  const [open, setOpen] = useState(false);
  const [selected, setSelected] = useState<OnlineCardItem | undefined>();
  const [formError, setFormError] = useState('');
  const [busy, setBusy] = useState(false);

  const [form] = Form.useForm<{ card_no?: string; user_id?: string; status?: string; reason: string }>();
  const [filterForm] = Form.useForm<{ user_id?: string }>();
  const sessionRef = useRef<string | null>(null);
  const flightRef = useRef(false);

  const list = useMobileListPagination<OnlineCardItem>({
    getKey: (item) => item.id,
    errorFallback: '在线卡读取失败',
    deps: [statusFilter, cardNo, userIdFilter],
    fetchPage: useCallback(
      async (page, pageSize, signal) => {
        const data = await listOnlineCards(
          {
            page,
            page_size: pageSize,
            ...(statusFilter ? { status: statusFilter } : {}),
            ...(cardNo ? { card_no: cardNo } : {}),
            ...(userIdFilter ? { user_id: userIdFilter } : {}),
          },
          signal,
        );
        if (!signal.aborted) {
          setPermissions(data.permissions || []);
        }
        return data;
      },
      [statusFilter, cardNo, userIdFilter],
    ),
  });

  const openEditor = (card?: OnlineCardItem) => {
    setSelected(card);
    sessionRef.current = adminSession.epoch();
    setFormError('');
    form.resetFields();
    form.setFieldsValue(card ? { status: card.status } : {});
    setOpen(true);
  };

  const save = async () => {
    if (flightRef.current) return;
    flightRef.current = true;
    setBusy(true);
    setFormError('');
    try {
      const values = await form.validateFields();
      if (sessionRef.current !== adminSession.epoch()) throw new Error('账号已变化，请重新打开');
      if (selected) {
        await updateOnlineCardStatus(selected.id, values);
      } else {
        await bindOnlineCard(values);
      }
      message.success('卡信息已保存');
      setOpen(false);
      await list.refresh();
    } catch (cause: unknown) {
      if (!isFormValidationError(cause)) setFormError(errorText(cause, '保存失败'));
    } finally {
      flightRef.current = false;
      setBusy(false);
    }
  };

  return (
    <div>
      <MobileStickyFilterBar
        searchValue={cardNoInput}
        searchPlaceholder="搜索在线卡号"
        searchAriaLabel="卡号关键词"
        onSearchChange={setCardNoInput}
        onSearchSubmit={(val) => setCardNo(val.trim())}
        filterCount={userIdFilter ? 1 : 0}
        onOpenFilter={() => {
          filterForm.setFieldsValue({ user_id: userIdFilter || undefined });
          setFilterOpen(true);
        }}
        pills={[
          { value: '', label: '全部' },
          ...Object.entries(labels).map(([value, label]) => ({ value, label })),
        ]}
        activePill={statusFilter}
        onPillChange={setStatusFilter}
        extraRight={
          permissions.includes('online_card.manage') ? (
            <Button type="primary" icon={<PlusOutlined />} style={{ minHeight: 44 }} onClick={() => openEditor()}>
              绑定卡
            </Button>
          ) : undefined
        }
      />

      <Alert
        type="info"
        showIcon
        style={{ marginBottom: 10 }}
        message="一个用户可绑定多张在线卡；解绑后钱包余额仍归原用户所有。"
      />

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="在线卡加载失败"
        unit="张"
        hasMore={list.hasMore}
        getKey={(item) => item.id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(row) => (
          <MobileCard
            title={<MobileCopyText text={row.card_no} label="在线卡号" />}
            status={<Tag color={statusColor[row.status] || 'default'}>{labels[row.status] || row.status}</Tag>}
            fields={[
              { label: '绑定用户 ID', value: <MobileCopyText text={row.user_id} label="用户 ID" />, fullWidth: true },
            ]}
            actions={
              permissions.includes('online_card.manage') && row.status !== 'unbound' ? (
                <Button size="small" onClick={() => openEditor(row)}>
                  修改状态
                </Button>
              ) : undefined
            }
          />
        )}
      />

      <BottomSheet
        open={filterOpen}
        onClose={() => setFilterOpen(false)}
        title="按用户 ID 筛选"
        footer={
          <>
            <Button
              onClick={() => {
                filterForm.resetFields();
                setUserIdFilter('');
                setFilterOpen(false);
              }}
            >
              重置
            </Button>
            <Button
              type="primary"
              onClick={async () => {
                const values = await filterForm.validateFields();
                setUserIdFilter(values.user_id?.trim() || '');
                setFilterOpen(false);
              }}
            >
              应用筛选
            </Button>
          </>
        }
      >
        <Form form={filterForm} layout="vertical">
          <Form.Item
            name="user_id"
            label="用户 ID"
            rules={[
              {
                validator: (_: unknown, value?: string) =>
                  !value?.trim() || isChargeUserID(value.trim())
                    ? Promise.resolve()
                    : Promise.reject(new Error('用户 ID 须为纯数字')),
              },
            ]}
          >
            <Input allowClear inputMode="numeric" placeholder="输入完整用户 ID" />
          </Form.Item>
        </Form>
      </BottomSheet>

      <BottomSheet
        open={open}
        onClose={() => {
          if (!flightRef.current) setOpen(false);
        }}
        title={selected ? '修改在线卡状态' : '核验并绑定在线卡'}
        saving={busy}
        footer={
          <>
            <Button disabled={busy} onClick={() => !flightRef.current && setOpen(false)}>
              取消
            </Button>
            <Button type="primary" loading={busy} onClick={() => void save()}>
              保存
            </Button>
          </>
        }
      >
        {formError && <Alert type="error" showIcon message={formError} style={{ marginBottom: 12 }} />}
        <Form form={form} layout="vertical" disabled={busy}>
          {selected ? (
            <>
              <div style={{ marginBottom: 12, fontSize: 13 }}>
                卡号 {selected.card_no} · 用户 {selected.user_id}
              </div>
              <Form.Item name="status" label="状态" rules={[{ required: true }]}>
                <Select options={Object.entries(labels).map(([value, label]) => ({ value, label }))} />
              </Form.Item>
            </>
          ) : (
            <>
              <Form.Item name="card_no" label="卡号" rules={[{ required: true, whitespace: true, max: 64 }]}>
                <Input placeholder="输入实体卡卡号" />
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
          <Form.Item name="reason" label="核验 / 处理依据" rules={[{ required: true, whitespace: true, max: 500 }]}>
            <Input.TextArea rows={3} />
          </Form.Item>
        </Form>
      </BottomSheet>
    </div>
  );
}
