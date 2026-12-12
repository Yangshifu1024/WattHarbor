import { CopyOutlined, DeleteOutlined, EditOutlined, PlusOutlined, PoweroffOutlined, ReloadOutlined } from '@ant-design/icons';
import { Alert, App, Button, Tag, Typography } from 'antd';
import { useCallback, useEffect, useRef, useState } from 'react';
import { adminSession, apiDelete, apiGet, apiPost, apiPut } from '../../api/client';
import { errorText, isAbortError } from '../../api/errorMessage';
import { LoadError } from '../../components/LoadError';
import { blankScheme, modes, type Scheme, type Template } from '../../pages/schemes/model';
import SchemeEditor from '../../pages/schemes/SchemeEditor';
import { MobileCard } from '../components/MobileCardList';
import { MobileConfirmSheet } from '../components/MobileConfirmSheet';
import { MobileDetailView } from '../components/MobileDetailView';

/**
 * 移动端计费模板页面：
 * 卡片流展示模板摘要，点击进入全屏 SchemeEditor；顶部附温和桌面编辑建议。
 */
export default function MobileTemplates() {
  const { message } = App.useApp();
  const [rows, setRows] = useState<Template[]>([]);
  const [permissions, setPermissions] = useState<string[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [editing, setEditing] = useState<{ template?: Template; scheme: Scheme }>();
  const [saving, setSaving] = useState(false);
  const [deleteTarget, setDeleteTarget] = useState<Template | null>(null);
  const [deleting, setDeleting] = useState(false);
  const loadedSession = useRef(adminSession.epoch());
  const loadVersion = useRef(0);
  const loadController = useRef<AbortController | null>(null);

  const assertSession = () => {
    if (loadedSession.current !== adminSession.epoch()) {
      throw new Error('账号已变化，请重新打开页面');
    }
  };

  const load = useCallback(async () => {
    loadController.current?.abort();
    const controller = new AbortController();
    loadController.current = controller;
    const current = ++loadVersion.current;
    setLoading(true);
    try {
      assertSession();
      const data = await apiGet<{ items: Template[]; permissions: string[] }>(
        '/api/v1/admin/settings/charging-schemes',
        undefined,
        controller.signal,
      );
      if (current !== loadVersion.current || controller.signal.aborted) return;
      setRows(data.items || []);
      setPermissions(data.permissions || []);
      setError('');
    } catch (e: unknown) {
      if (isAbortError(e) || controller.signal.aborted) return;
      if (current === loadVersion.current) setError(errorText(e, '计费方案读取失败'));
    } finally {
      if (current === loadVersion.current && !controller.signal.aborted) setLoading(false);
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    loadController.current = controller;
    const current = ++loadVersion.current;
    void apiGet<{ items: Template[]; permissions: string[] }>(
      '/api/v1/admin/settings/charging-schemes',
      undefined,
      controller.signal,
    )
      .then((data) => {
        if (current !== loadVersion.current || controller.signal.aborted || loadedSession.current !== adminSession.epoch()) return;
        setRows(data.items || []);
        setPermissions(data.permissions || []);
        setError('');
        setLoading(false);
      })
      .catch((e: unknown) => {
        if (isAbortError(e) || controller.signal.aborted) return;
        if (current === loadVersion.current) {
          setError(errorText(e, '计费方案读取失败'));
          setLoading(false);
        }
      });
    return () => {
      loadVersion.current += 1;
      controller.abort();
    };
  }, []);

  const save = async (scheme: Scheme) => {
    if (!editing || saving) return;
    assertSession();
    setSaving(true);
    try {
      if (editing.template) {
        await apiPut(`/api/v1/admin/settings/charging-schemes/${editing.template.id}`, {
          scheme,
          expected_version: editing.template.version,
        });
      } else {
        await apiPost('/api/v1/admin/settings/charging-schemes', { scheme });
      }
      setEditing(undefined);
      message.success('完整充电方案已保存');
      await load();
    } finally {
      setSaving(false);
    }
  };

  const setStatus = async (row: Template) => {
    try {
      assertSession();
      await apiPost(`/api/v1/admin/settings/charging-schemes/${row.id}/status`, {
        expected_version: row.version,
        status: row.status === 'active' ? 'disabled' : 'active',
      });
      message.success(row.status === 'active' ? '模板已停用' : '模板已启用');
      await load();
    } catch (e: unknown) {
      message.error(errorText(e, '状态更新失败'));
    }
  };

  const confirmDelete = async () => {
    if (!deleteTarget || deleting) return;
    setDeleting(true);
    try {
      assertSession();
      await apiDelete(`/api/v1/admin/settings/charging-schemes/${deleteTarget.id}`, {
        expected_version: deleteTarget.version,
      });
      message.success('模板已删除');
      setDeleteTarget(null);
      await load();
    } catch (e: unknown) {
      message.error(errorText(e, '删除失败'));
    } finally {
      setDeleting(false);
    }
  };

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
      <Alert
        type="info"
        showIcon
        message="复杂多时段分时与阶梯规则建议在桌面端编辑"
        description="模板编辑、停用或删除不会改变已应用到站点/设备的方案及历史订单快照。"
      />
      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
        <Button icon={<ReloadOutlined />} loading={loading} onClick={() => void load()}>
          刷新
        </Button>
        {permissions.includes('pricing.rule.create') && (
          <Button type="primary" icon={<PlusOutlined />} onClick={() => setEditing({ scheme: blankScheme() })}>
            新建充电方案
          </Button>
        )}
      </div>

      {error && <LoadError title="计费方案读取失败" detail={error} onRetry={() => void load()} />}

      <div className="wh-mob-card-stack">
        {rows.map((r) => (
          <MobileCard
            key={r.id}
            title={r.scheme.name}
            status={<Tag color={r.status === 'active' ? 'green' : 'default'}>{r.status === 'active' ? '启用' : '停用'}</Tag>}
            fields={[
              { label: '版本', value: `v${r.version}`, tabular: true },
              { label: '套餐数', value: `${r.scheme.packages.length} 档`, tabular: true },
              {
                label: '用户入口模式',
                value: [...new Set(r.scheme.packages.map((p) => modes[p.mode]))].join('、') || '—',
                fullWidth: true,
              },
            ]}
            actions={
              <>
                {permissions.includes('pricing.rule.update') && (
                  <>
                    <Button
                      size="small"
                      icon={<EditOutlined />}
                      onClick={() => setEditing({ template: r, scheme: structuredClone(r.scheme) })}
                    >
                      编辑与预览
                    </Button>
                    <Button size="small" icon={<PoweroffOutlined />} onClick={() => void setStatus(r)}>
                      {r.status === 'active' ? '停用' : '启用'}
                    </Button>
                  </>
                )}
                {permissions.includes('pricing.rule.create') && (
                  <Button
                    size="small"
                    icon={<CopyOutlined />}
                    onClick={() =>
                      setEditing({
                        scheme: { ...structuredClone(r.scheme), name: `${r.scheme.name}（副本）` },
                      })
                    }
                  >
                    复制
                  </Button>
                )}
                {permissions.includes('pricing.rule.update') && (
                  <Button size="small" danger icon={<DeleteOutlined />} onClick={() => setDeleteTarget(r)}>
                    删除
                  </Button>
                )}
              </>
            }
          />
        ))}
        {!loading && rows.length === 0 && !error && (
          <div className="wh-mob-card">
            <Typography.Text type="secondary">暂无计费方案模板</Typography.Text>
          </div>
        )}
      </div>

      <MobileDetailView
        open={Boolean(editing)}
        onBack={() => {
          if (!saving) setEditing(undefined);
        }}
        backLabel="返回模板"
        title={editing?.template ? '编辑充电方案' : '新建充电方案'}
      >
        {editing && (
          <div className="wh-mob-card" style={{ overflowX: 'auto' }}>
            <SchemeEditor
              key={editing.template?.id || 'new'}
              value={editing.scheme}
              saving={saving}
              onSave={save}
            />
          </div>
        )}
      </MobileDetailView>

      <MobileConfirmSheet
        open={Boolean(deleteTarget)}
        onClose={() => !deleting && setDeleteTarget(null)}
        onConfirm={() => void confirmDelete()}
        title="删除计费模板确认"
        danger
        loading={deleting}
        confirmText="确认删除"
        summary={deleteTarget ? `模板：${deleteTarget.scheme.name}（v${deleteTarget.version}）` : undefined}
        warning="已应用到站点/设备的方案副本与历史订单快照不受影响。"
      />
    </div>
  );
}
