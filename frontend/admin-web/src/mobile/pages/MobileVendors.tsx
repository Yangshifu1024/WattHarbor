import { EditOutlined, PlusOutlined, PoweroffOutlined } from '@ant-design/icons';
import { Alert, App, Button, Form, Input, Select, Tag } from 'antd';
import { useCallback, useRef, useState } from 'react';
import { apiGet, apiPost, apiPut } from '../../api/client';
import { listVendors, vendorProtocolLabel, type Vendor } from '../../api/vendors';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import { BottomSheet } from '../components/BottomSheet';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileConfirmSheet } from '../components/MobileConfirmSheet';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';

type VendorForm = Pick<Vendor, 'vendor_code' | 'vendor_name' | 'adapter_class' | 'status'>;
const protocolOptions = [{ value: 'dc589', label: 'DC589' }];
const statusOptions = [{ value: 'enabled', label: '已启用' }, { value: 'disabled', label: '已停用' }];
const errorMessage = (cause: unknown) => (cause instanceof Error ? cause.message : '厂商保存失败，请稍后重试');

/**
 * 移动端设备厂商管理：
 * 状态快筛 + 厂商卡片流 + 启停确认 Sheet + 底部 Sheet 新增/编辑。
 */
export default function MobileVendors() {
  const { message } = App.useApp();
  const [keywordInput, setKeywordInput] = useState('');
  const [keyword, setKeyword] = useState('');
  const [status, setStatus] = useState('');
  const [permissions, setPermissions] = useState<string[]>([]);
  const [open, setOpen] = useState(false);
  const [editing, setEditing] = useState<Vendor | null>(null);
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState('');
  const [pendingID, setPendingID] = useState<number | null>(null);
  const [disableTarget, setDisableTarget] = useState<Vendor | null>(null);
  const submitting = useRef(false);
  const [form] = Form.useForm<VendorForm>();

  const canCreate = permissions.includes('vendor.create');
  const canUpdate = permissions.includes('vendor.update');
  const legacyProtocol = editing && (editing.adapter_class !== 'dc589' || editing.protocol !== 'tcp') ? editing : null;

  const list = useMobileListPagination<Vendor>({
    getKey: (item) => item.id,
    errorFallback: '厂商列表读取失败',
    deps: [keyword, status],
    fetchPage: useCallback(
      async (page, pageSize, signal) => {
        const result = await listVendors({ page, page_size: pageSize, keyword, status }, false, signal);
        if (!signal.aborted) {
          setPermissions(result.permissions || []);
        }
        return result;
      },
      [keyword, status],
    ),
  });

  const showEditor = async (vendor?: Vendor) => {
    if (pendingID !== null) return;
    let detail = vendor || null;
    if (vendor) {
      setPendingID(vendor.id);
      try {
        detail = await apiGet<Vendor>(`/api/v1/admin/vendors/${vendor.id}`);
      } catch (cause: unknown) {
        message.error(errorMessage(cause));
        return;
      } finally {
        setPendingID(null);
      }
    }
    setEditing(detail);
    setSaveError('');
    form.resetFields();
    form.setFieldsValue(
      detail
        ? {
            vendor_code: detail.vendor_code,
            vendor_name: detail.vendor_name,
            adapter_class: detail.adapter_class,
            status: detail.status,
          }
        : { status: 'enabled' },
    );
    setOpen(true);
  };

  const save = async () => {
    if (submitting.current) return;
    submitting.current = true;
    try {
      const values = await form.validateFields();
      const body = {
        vendor_code: editing?.vendor_code || values.vendor_code.trim(),
        vendor_name: values.vendor_name.trim(),
        adapter_class: values.adapter_class,
        protocol: editing?.protocol || 'tcp',
        status: values.status,
      };
      setSaving(true);
      setSaveError('');
      if (editing) await apiPut(`/api/v1/admin/vendors/${editing.id}`, body);
      else await apiPost('/api/v1/admin/vendors', body);
      message.success(editing ? '厂商已保存' : '厂商已创建');
      setOpen(false);
      form.resetFields();
      await list.refresh();
    } catch (cause: unknown) {
      if (!(cause && typeof cause === 'object' && 'errorFields' in cause)) setSaveError(errorMessage(cause));
    } finally {
      submitting.current = false;
      setSaving(false);
    }
  };

  const changeStatus = async (vendor: Vendor, nextStatus: Vendor['status']) => {
    setPendingID(vendor.id);
    try {
      const detail = await apiGet<Vendor>(`/api/v1/admin/vendors/${vendor.id}`);
      await apiPut(`/api/v1/admin/vendors/${vendor.id}`, {
        vendor_code: detail.vendor_code,
        vendor_name: detail.vendor_name,
        adapter_class: detail.adapter_class,
        protocol: detail.protocol,
        status: nextStatus,
      });
      message.success(nextStatus === 'enabled' ? '厂商已启用' : '厂商已停用');
      setDisableTarget(null);
      await list.refresh();
    } catch (cause: unknown) {
      message.error(errorMessage(cause));
    } finally {
      setPendingID(null);
    }
  };

  return (
    <div>
      <MobileStickyFilterBar
        searchValue={keywordInput}
        searchPlaceholder="搜索厂商编码或名称"
        searchAriaLabel="厂商关键词"
        onSearchChange={setKeywordInput}
        onSearchSubmit={(val) => setKeyword(val.trim())}
        pills={[
          { value: '', label: '全部' },
          ...statusOptions,
        ]}
        activePill={status}
        onPillChange={setStatus}
        extraRight={
          canCreate ? (
            <Button
              type="primary"
              icon={<PlusOutlined />}
              disabled={pendingID !== null}
              style={{ minHeight: 44 }}
              onClick={() => void showEditor()}
            >
              新建
            </Button>
          ) : undefined
        }
      />

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="厂商列表加载失败"
        unit="个"
        hasMore={list.hasMore}
        getKey={(item) => item.id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(vendor) => (
          <MobileCard
            title={vendor.vendor_name}
            status={
              <Tag color={vendor.status === 'enabled' ? 'green' : 'default'}>
                {vendor.status === 'enabled' ? '已启用' : '已停用'}
              </Tag>
            }
            fields={[
              { label: '厂商 ID', value: <MobileCopyText text={String(vendor.id)} label="厂商 ID" /> },
              { label: '厂商编码', value: <MobileCopyText text={vendor.vendor_code} label="厂商编码" /> },
              { label: '设备协议', value: vendorProtocolLabel(vendor), fullWidth: true },
            ]}
            actions={
              canUpdate && (
                <>
                  <Button
                    size="small"
                    icon={<EditOutlined />}
                    disabled={pendingID !== null}
                    onClick={() => void showEditor(vendor)}
                  >
                    编辑
                  </Button>
                  <Button
                    size="small"
                    danger={vendor.status === 'enabled'}
                    icon={<PoweroffOutlined />}
                    loading={pendingID === vendor.id}
                    disabled={pendingID !== null && pendingID !== vendor.id}
                    onClick={() => {
                      if (vendor.status === 'disabled') {
                        void changeStatus(vendor, 'enabled');
                      } else {
                        setDisableTarget(vendor);
                      }
                    }}
                  >
                    {vendor.status === 'enabled' ? '停用' : '启用'}
                  </Button>
                </>
              )
            }
          />
        )}
      />

      <BottomSheet
        open={open}
        onClose={() => !saving && setOpen(false)}
        title={editing ? '编辑厂商' : '新建厂商'}
        saving={saving}
        footer={
          <>
            <Button disabled={saving} onClick={() => setOpen(false)}>
              取消
            </Button>
            <Button type="primary" loading={saving} onClick={() => void save()}>
              保存
            </Button>
          </>
        }
      >
        {saveError && <Alert type="error" showIcon message="厂商保存失败" description={saveError} style={{ marginBottom: 12 }} />}
        <Form form={form} name="mobile_vendor_editor" layout="vertical" disabled={saving}>
          <Form.Item
            name="vendor_code"
            label="厂商编码"
            normalize={(value: string) => value.trim()}
            extra={editing ? '厂商编码创建后不可修改。' : '1–64 位字母、数字、下划线或短横线。'}
            rules={[
              { required: true, message: '请填写厂商编码' },
              { pattern: /^[A-Za-z0-9_-]{1,64}$/, message: '厂商编码须为 1–64 位字母、数字、下划线或短横线' },
            ]}
          >
            <Input readOnly={Boolean(editing)} maxLength={64} placeholder="如：vendor_a" />
          </Form.Item>
          <Form.Item
            name="vendor_name"
            label="厂商名称"
            rules={[
              { required: true, whitespace: true, message: '请填写厂商名称' },
              {
                validator: (_: unknown, value: string | undefined) =>
                  !value || [...value.trim()].length <= 128 ? Promise.resolve() : Promise.reject(new Error('厂商名称最多 128 个字符')),
              },
            ]}
          >
            <Input maxLength={256} placeholder="厂商名称" />
          </Form.Item>
          <Form.Item
            name="adapter_class"
            label="设备协议"
            rules={[{ required: true, message: '请选择设备协议' }]}
            extra={legacyProtocol ? '保留该厂商现有的设备协议。' : '当前支持 DC589 协议，使用 TCP 连接。'}
          >
            <Select
              aria-label="设备协议"
              placeholder="请选择设备协议"
              allowClear={!legacyProtocol}
              disabled={saving || Boolean(legacyProtocol)}
              options={
                legacyProtocol
                  ? [{ value: legacyProtocol.adapter_class, label: vendorProtocolLabel(legacyProtocol) }]
                  : protocolOptions
              }
            />
          </Form.Item>
          <Form.Item name="status" label="状态" rules={[{ required: true, message: '请选择厂商状态' }]}>
            <Select options={statusOptions} />
          </Form.Item>
        </Form>
      </BottomSheet>

      <MobileConfirmSheet
        open={Boolean(disableTarget)}
        onClose={() => pendingID === null && setDisableTarget(null)}
        onConfirm={() => disableTarget && void changeStatus(disableTarget, 'disabled')}
        title={`停用厂商「${disableTarget?.vendor_name || ''}」确认`}
        danger
        loading={disableTarget != null && pendingID === disableTarget.id}
        confirmText="确认停用"
        warning="停用后，该厂商的设备将无法注册和新增。"
      />
    </div>
  );
}
