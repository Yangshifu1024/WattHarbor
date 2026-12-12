import { EditOutlined, PlusOutlined, StopOutlined } from '@ant-design/icons';
import { App, Button, Form, Input, Select, Tag, Typography } from 'antd';
import dayjs from 'dayjs';
import { useCallback, useState } from 'react';
import {
  createAnnouncement,
  listAnnouncements,
  updateAnnouncement,
  withdrawAnnouncement,
  type AnnouncementItem,
} from '../../api/announcements';
import { useAdminSession } from '../../context/AdminSessionContext';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileConfirmSheet } from '../components/MobileConfirmSheet';
import { MobileDetailView } from '../components/MobileDetailView';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';

const statusLabels: Record<string, string> = {
  draft: '草稿',
  published: '已发布',
  expired: '已过期或下线',
};
const scopeLabels: Record<string, string> = {
  global: '全局',
  station: '站点',
  city: '城市',
};

/**
 * 移动端公告管理：
 * 状态与范围快筛 + 公告卡片流 + 全屏新建/编辑公告表单 + 下线确认 Sheet。
 */
export default function MobileAnnouncements() {
  const { message } = App.useApp();
  const { hasPermission } = useAdminSession();
  const canManage = hasPermission('announcement.create');

  const [statusFilter, setStatusFilter] = useState('');
  const [scopeFilter, setScopeFilter] = useState('');
  const [editorOpen, setEditorOpen] = useState(false);
  const [editing, setEditing] = useState<AnnouncementItem | null>(null);
  const [saving, setSaving] = useState(false);
  const [withdrawTarget, setWithdrawTarget] = useState<AnnouncementItem | null>(null);
  const [withdrawing, setWithdrawing] = useState(false);
  const [form] = Form.useForm();

  const list = useMobileListPagination<AnnouncementItem>({
    getKey: (item) => item.id,
    errorFallback: '公告列表读取失败',
    deps: [statusFilter, scopeFilter],
    fetchPage: useCallback(
      (page, pageSize, signal) =>
        listAnnouncements(
          {
            page,
            page_size: pageSize,
            ...(statusFilter ? { status: statusFilter } : {}),
            ...(scopeFilter ? { scope: scopeFilter } : {}),
          },
          signal,
        ),
      [statusFilter, scopeFilter],
    ),
  });

  const openEditor = (item: AnnouncementItem | null) => {
    setEditing(item);
    form.resetFields();
    if (item) {
      form.setFieldsValue({
        title: item.title,
        content: item.content,
        scope: item.scope,
        target_ids: (item.target_ids ?? []).join(', '),
        start_at_str: item.start_at ? dayjs(item.start_at).format('YYYY-MM-DDTHH:mm') : '',
        end_at_str: item.end_at ? dayjs(item.end_at).format('YYYY-MM-DDTHH:mm') : '',
      });
    } else {
      form.setFieldsValue({ scope: 'global', start_at_str: dayjs().format('YYYY-MM-DDTHH:mm') });
    }
    setEditorOpen(true);
  };

  const save = async () => {
    if (saving) return;
    try {
      const v = await form.validateFields();
      const start = dayjs(v.start_at_str);
      if (!start.isValid()) {
        message.error('请选择有效的开始时间');
        return;
      }
      const end = v.end_at_str ? dayjs(v.end_at_str) : undefined;
      if (end && !end.isValid()) {
        message.error('结束时间格式无效');
        return;
      }
      const payload = {
        title: v.title,
        content: v.content,
        scope: v.scope,
        target_ids:
          v.scope === 'global'
            ? []
            : (v.target_ids || '')
                .split(',')
                .map((s: string) => s.trim())
                .filter(Boolean),
        start_at: start.toISOString(),
        end_at: end ? end.toISOString() : undefined,
      };
      setSaving(true);
      if (editing) await updateAnnouncement(editing.id, payload);
      else await createAnnouncement(payload);
      message.success(editing ? '公告已更新' : '公告已发布');
      setEditorOpen(false);
      await list.refresh();
    } catch (e: unknown) {
      if (e && typeof e === 'object' && 'errorFields' in e) return;
      message.error(e instanceof Error ? e.message : '操作失败');
    } finally {
      setSaving(false);
    }
  };

  const confirmWithdraw = async () => {
    if (!withdrawTarget || withdrawing) return;
    setWithdrawing(true);
    try {
      await withdrawAnnouncement(withdrawTarget.id);
      message.success('公告已下线');
      setWithdrawTarget(null);
      await list.refresh();
    } catch (e: unknown) {
      message.error(e instanceof Error ? e.message : '公告下线失败');
    } finally {
      setWithdrawing(false);
    }
  };

  return (
    <div>
      <MobileStickyFilterBar
        showSearch={false}
        pills={[
          { value: '', label: '全部状态' },
          { value: 'published', label: '已发布' },
          { value: 'draft', label: '草稿' },
          { value: 'expired', label: '已过期/下线' },
        ]}
        activePill={statusFilter}
        onPillChange={setStatusFilter}
        extraRight={
          <div style={{ display: 'flex', gap: 8, width: '100%', justifyContent: 'space-between' }}>
            <Select
              allowClear
              placeholder="全部范围"
              value={scopeFilter || undefined}
              style={{ minWidth: 120 }}
              onChange={(v) => setScopeFilter(v || '')}
              options={[
                { value: 'global', label: '全局' },
                { value: 'station', label: '站点' },
                { value: 'city', label: '城市' },
              ]}
            />
            {canManage && (
              <Button type="primary" icon={<PlusOutlined />} style={{ minHeight: 44 }} onClick={() => openEditor(null)}>
                新建公告
              </Button>
            )}
          </div>
        }
      />

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="公告列表加载失败"
        unit="条"
        hasMore={list.hasMore}
        getKey={(item) => item.id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(item) => (
          <MobileCard
            title={item.title}
            status={
              <Tag color={item.status === 'published' ? 'green' : item.status === 'draft' ? 'blue' : 'default'}>
                {statusLabels[item.status] || item.status}
              </Tag>
            }
            fields={[
              { label: '范围', value: scopeLabels[item.scope] || item.scope },
              { label: '目标站点', value: item.target_ids?.length ? item.target_ids.join(', ') : '全部' },
            ]}
            bodyExtra={
              <Typography.Paragraph ellipsis={{ rows: 3 }} style={{ marginBottom: 0, fontSize: 13 }}>
                {item.content}
              </Typography.Paragraph>
            }
            footerLeft={item.start_at ? `生效：${dayjs(item.start_at).format('YYYY-MM-DD HH:mm')}` : undefined}
            actions={
              canManage && (
                <>
                  {item.scope !== 'city' && (
                    <Button size="small" icon={<EditOutlined />} onClick={() => openEditor(item)}>
                      编辑
                    </Button>
                  )}
                  {item.status === 'published' && (
                    <Button size="small" danger icon={<StopOutlined />} onClick={() => setWithdrawTarget(item)}>
                      下线
                    </Button>
                  )}
                </>
              )
            }
          />
        )}
      />

      <MobileDetailView
        open={editorOpen}
        onBack={() => !saving && setEditorOpen(false)}
        backLabel="返回公告"
        title={editing ? '编辑公告' : '新建公告'}
        footer={
          <>
            <Button disabled={saving} onClick={() => setEditorOpen(false)}>
              取消
            </Button>
            <Button type="primary" loading={saving} onClick={() => void save()}>
              保存发布
            </Button>
          </>
        }
      >
        <div className="wh-mob-card">
          {editing?.status === 'expired' && (
            <Typography.Paragraph type="warning">公告已下线，保存修改不会重新发布。</Typography.Paragraph>
          )}
          <Form form={form} layout="vertical" disabled={saving}>
            <Form.Item name="title" label="标题" rules={[{ required: true }]}>
              <Input maxLength={128} />
            </Form.Item>
            <Form.Item name="content" label="内容" rules={[{ required: true }]}>
              <Input.TextArea rows={5} />
            </Form.Item>
            <Form.Item
              name="scope"
              label="发布范围"
              initialValue="global"
              rules={[{ required: true }]}
              extra="站点公告发布后会显示在对应站点详情。"
            >
              <Select
                options={[
                  { value: 'global', label: '全局' },
                  { value: 'station', label: '站点' },
                ]}
              />
            </Form.Item>
            <Form.Item name="target_ids" label="目标站点 ID（逗号分隔；全局可留空）">
              <Input placeholder="如：1, 2" />
            </Form.Item>
            <Form.Item name="start_at_str" label="开始时间" rules={[{ required: true, message: '请选择开始时间' }]}>
              <input type="datetime-local" aria-label="公告开始时间" className="wh-mob-native-date" />
            </Form.Item>
            <Form.Item name="end_at_str" label="结束时间（选填）">
              <input type="datetime-local" aria-label="公告结束时间" className="wh-mob-native-date" />
            </Form.Item>
          </Form>
        </div>
      </MobileDetailView>

      <MobileConfirmSheet
        open={Boolean(withdrawTarget)}
        onClose={() => !withdrawing && setWithdrawTarget(null)}
        onConfirm={() => void confirmWithdraw()}
        title="下线公告确认"
        danger
        loading={withdrawing}
        confirmText="确认下线"
        summary={withdrawTarget?.title}
        warning="下线后，充电用户将不再看到这条公告。"
      />
    </div>
  );
}
