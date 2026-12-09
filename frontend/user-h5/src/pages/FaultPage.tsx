import { useCallback, useEffect, useRef, useState } from 'react';
import { useSearchParams } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';
import { resolveFaultDevice } from '../utils/scan';
import { useAsyncOperation } from '../utils/useAsyncOperation';

const faultTypes = ['机械损坏', '电气异常', '通讯异常', '显示异常', '其他'];
const faultValues = ['mechanical', 'electrical', 'communication', 'display', 'other'];
const statuses: Record<string, string> = {
  open: '待派单',
  dispatched: '处理中',
  fixed: '已修复',
  closed: '已关闭',
};
const eventLabels: Record<string, string> = {
  reported: '已提交报修',
  dispatched: '已派单',
  reassigned: '已重新指派',
  fixed: '已标记修复',
  closed: '已关闭',
};

export function FaultPage() {
  const [searchParams] = useSearchParams();
  const initialDeviceId = (searchParams.get('device_id') || '').trim();
  const { token, generation: sessionGen } = useSession();

  const [deviceId, setDeviceId] = useState(initialDeviceId);
  const canChangeDevice = !initialDeviceId;
  const [manualCode, setManualCode] = useState('');
  const [deviceError, setDeviceError] = useState('');
  const [resolving, setResolving] = useState(false);
  const [faultTypeIndex, setFaultTypeIndex] = useState(0);
  const [description, setDescription] = useState('');
  const [needsLogin, setNeedsLogin] = useState(!session.token);
  const [error, setError] = useState('');
  const [historyError, setHistoryError] = useState('');
  const [notice, setNotice] = useState('');
  const [reports, setReports] = useState<any[]>([]);
  const [reportsPage, setReportsPage] = useState(1);
  const [reportsHasMore, setReportsHasMore] = useState(false);
  const [loadingReports, setLoadingReports] = useState(false);
  const [expandedReport, setExpandedReport] = useState('');
  const [reportHistory, setReportHistory] = useState<any[]>([]);
  const [reportHistoryLoading, setReportHistoryLoading] = useState(false);
  const [reportHistoryError, setReportHistoryError] = useState('');

  const op = useAsyncOperation(sessionGen);
  const reportsGenRef = useRef(0);
  const historyGenRef = useRef(0);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      reportsGenRef.current++;
      historyGenRef.current++;
    };
  }, []);

  const discardReports = useCallback(() => {
    reportsGenRef.current++;
    historyGenRef.current++;
    setReports([]);
    setReportsPage(1);
    setReportsHasMore(false);
    setHistoryError('');
    setNotice('');
    setExpandedReport('');
    setReportHistory([]);
    setReportHistoryLoading(false);
    setReportHistoryError('');
    setLoadingReports(false);
  }, []);

  const loadReports = useCallback(
    async (reset = false, currentPage = reportsPage, hasMoreFlag = reportsHasMore) => {
      if (!session.token || !mountedRef.current) return;
      const page = reset ? 1 : currentPage + 1;
      if (!reset && !hasMoreFlag) return;
      const generation = ++reportsGenRef.current;
      const sess = session.generation;
      setLoadingReports(true);
      setHistoryError('');
      try {
        const result = await session.request('GET', '/user/device/fault-reports', { page, page_size: 20 });
        if (!mountedRef.current || generation !== reportsGenRef.current || sess !== session.generation) return;
        const items = Array.isArray(result?.items)
          ? result.items.map((item: any) => ({
              ...item,
              report_id: String(item.id),
              statusText: statuses[item.status] || item.status,
              createdText: String(item.created_at || '').replace('T', ' ').slice(0, 16),
            }))
          : [];
        setReports((prev) => (reset ? items : prev.concat(items)));
        setReportsPage(page);
        setReportsHasMore(reset ? items.length < (result?.total || 0) : page * 20 < (result?.total || 0));
      } catch (e) {
        if (mountedRef.current && generation === reportsGenRef.current && sess === session.generation) {
          setHistoryError((e as Error).message || '报修进度读取失败');
        }
      } finally {
        if (mountedRef.current && generation === reportsGenRef.current && sess === session.generation) {
          setLoadingReports(false);
        }
      }
    },
    [reportsHasMore, reportsPage],
  );

  useEffect(() => {
    setDeviceId(initialDeviceId);
  }, [initialDeviceId]);

  useEffect(() => {
    const loggedIn = !!token;
    setNeedsLogin(!loggedIn);
    discardReports();
    if (loggedIn) {
      loadReports(true, 1, false);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      if (!mountedRef.current) return;
      discardReports();
      setNeedsLogin(false);
      await loadReports(true, 1, false);
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '登录失败');
    }
  }

  async function identifyDevice() {
    if (resolving || op.busy) return;
    setResolving(true);
    setDeviceError('');
    try {
      const resolved = await resolveFaultDevice(session, manualCode.trim());
      if (!mountedRef.current) return;
      setDeviceId(resolved);
      setManualCode('');
      setError('');
    } catch (e) {
      if (mountedRef.current) {
        setDeviceError((e as Error).message || '无法识别设备，请输入设备编号或端口码');
      }
    } finally {
      if (mountedRef.current) setResolving(false);
    }
  }

  async function toggleHistory(reportId: string, forceOpen = false) {
    if (!reportId) return;
    if (!forceOpen && expandedReport === reportId) {
      historyGenRef.current++;
      setExpandedReport('');
      setReportHistory([]);
      setReportHistoryLoading(false);
      setReportHistoryError('');
      return;
    }
    const generation = ++historyGenRef.current;
    const sess = session.generation;
    setExpandedReport(reportId);
    setReportHistory([]);
    setReportHistoryLoading(true);
    setReportHistoryError('');
    try {
      const result = await session.request(
        'GET',
        `/user/device/fault-reports/${encodeURIComponent(reportId)}/history`,
        { page: 1, page_size: 100 },
      );
      if (!mountedRef.current || generation !== historyGenRef.current || sess !== session.generation) return;
      const items = Array.isArray(result?.items)
        ? result.items.map((item: any) => ({
            ...item,
            eventText: eventLabels[item.event_type] || item.event_type,
            fromStatusText: statuses[item.from_status] || item.from_status || '',
            toStatusText: statuses[item.to_status] || item.to_status || '',
            createdText: String(item.created_at || '').replace('T', ' ').slice(0, 16),
          }))
        : [];
      setReportHistory(items);
    } catch (e) {
      if (mountedRef.current && generation === historyGenRef.current && sess === session.generation) {
        setReportHistoryError((e as Error).message || '处理记录读取失败');
      }
    } finally {
      if (mountedRef.current && generation === historyGenRef.current && sess === session.generation) {
        setReportHistoryLoading(false);
      }
    }
  }

  async function submit() {
    if (op.busy) return;
    if (!session.token) {
      setNeedsLogin(true);
      setError('请先登录后提交报修');
      return;
    }
    if (!deviceId || !/^[A-Za-z0-9_-]{1,64}$/.test(deviceId)) {
      setError('请先识别需要报修的设备');
      return;
    }
    if (description.length > 2000) {
      setError('故障说明最多 2000 字');
      return;
    }
    const operation = op.begin();
    if (!operation) return;
    setError('');
    setNotice('');
    try {
      const result = await session.request('POST', '/user/device/report-fault', {
        device_id: deviceId,
        fault_type: faultValues[faultTypeIndex],
        description: description.trim() || null,
      });
      if (!op.isVisible(operation)) return;
      if (!result || typeof result.id !== 'string' || !/^[1-9]\d{0,19}$/.test(result.id) || result.status !== 'open') {
        throw new Error('报修结果未确认，请重试');
      }
      setNotice(`报修已收到（${result.id}），可在下方查看处理进度。`);
      setDescription('');
      await loadReports(true, 1, false);
    } catch (e) {
      if (op.isVisible(operation)) {
        setError((e as Error).message || '提交失败，请重试');
        setNeedsLogin(!session.token);
      }
    } finally {
      op.finish(operation);
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="设备报修" />
      {needsLogin && (
        <LoginGate desc="登录后提交设备报修并追踪处理进度" actionLabel="微信登录" onLogin={handleLogin} />
      )}
      <div className="card">
        <div className="heading">报修设备</div>
        {deviceId ? (
          <div className="fault-device-line">
            <span className="device">设备编号 · {deviceId}</span>
            {canChangeDevice && (
              <button
                type="button"
                className="account-action"
                data-size="mini"
                disabled={op.busy}
                onClick={() => {
                  if (!canChangeDevice || op.busy) return;
                  setDeviceId('');
                  setManualCode('');
                  setDeviceError('');
                  setError('');
                  setNotice('');
                }}
              >
                更换设备
              </button>
            )}
          </div>
        ) : (
          <div>
            <input
              aria-label="报修设备编号或端口码"
              placeholder="输入设备编号或端口码"
              maxLength={2048}
              value={manualCode}
              disabled={resolving}
              onChange={(e) => {
                setManualCode(e.target.value);
                setDeviceError('');
              }}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && manualCode.trim()) identifyDevice();
              }}
            />
            <button
              type="button"
              className="account-action"
              onClick={identifyDevice}
              disabled={resolving || !manualCode.trim()}
            >
              {resolving ? '正在识别…' : '识别报修设备'}
            </button>
            {deviceError && <div className="error">{deviceError}</div>}
          </div>
        )}
        <div className="field" style={{ borderBottom: 0, paddingBottom: 4 }}>
          <div style={{ fontSize: 13, fontWeight: 600, color: 'var(--text-secondary)', marginBottom: 6 }}>故障类型</div>
          <div className="chip-group" role="radiogroup" aria-label="故障类型">
            {faultTypes.map((label, idx) => (
              <button
                type="button"
                role="radio"
                aria-checked={faultTypeIndex === idx}
                key={label}
                className={`chip-option${faultTypeIndex === idx ? ' active' : ''}`}
                onClick={() => setFaultTypeIndex(idx)}
              >
                {label}
              </button>
            ))}
          </div>
        </div>
        <textarea
          className="account-description"
          placeholder="描述故障现象、发生时间和已尝试的处理方式"
          maxLength={2000}
          value={description}
          onChange={(e) => setDescription(e.target.value)}
        />
        <div className="text-secondary">请勿填写个人密码或支付信息。</div>
        <button
          type="button"
          className="account-action"
          data-variant="primary"
          onClick={submit}
          disabled={op.busy || !deviceId}
        >
          {op.busy ? '提交中…' : '提交报修'}
        </button>
      </div>
      {notice && <div className="card success">{notice}</div>}
      {error && (
        <div className="card error">
          <div>{error}</div>
          <button type="button" className="account-action" onClick={submit} disabled={op.busy}>
            重试
          </button>
        </div>
      )}
      <div className="card">
        <div className="heading">我的报修</div>
        {reports.map((item, index) => (
          <div className="report-row" key={String(item?.report_id ?? index)}>
            <div className="report-head">
              <span>{item?.device_id}</span>
              <span className="status">{item?.statusText}</span>
            </div>
            <div className="text-secondary">
              报修单 {item?.report_id} · {item?.createdText}
            </div>
            {item?.description && <div className="report-description">{item?.description}</div>}
            <button
              type="button"
              className="account-action history-toggle"
              data-size="mini"
              onClick={() => toggleHistory(item.report_id)}
            >
              {expandedReport === item?.report_id ? '收起处理记录' : '查看处理记录'}
            </button>
            {expandedReport === item?.report_id && (
              <div className="history-box">
                {reportHistoryLoading && <div className="text-secondary">正在读取处理记录…</div>}
                {reportHistory.map((h, hIdx) => (
                  <div className="timeline-row" key={String(h?.event_id ?? hIdx)}>
                    <div className="timeline-axis">
                      <span className={`timeline-dot${hIdx === 0 ? ' active' : ''}`} />
                      <span className="timeline-line" />
                    </div>
                    <div className="timeline-body">
                      <div style={{ fontWeight: 600 }}>
                        {h?.eventText} · <span className="text-secondary" style={{ fontWeight: 400 }}>{h?.createdText}</span>
                      </div>
                      {(h?.fromStatusText || h?.toStatusText) && (
                        <div className="text-secondary">
                          {h?.fromStatusText || '—'} → {h?.toStatusText || '—'}
                        </div>
                      )}
                      {h?.note && <div className="history-note">{h?.note}</div>}
                    </div>
                  </div>
                ))}
                {reportHistoryError && (
                  <div className="error">
                    <div>{reportHistoryError}</div>
                    <button
                      type="button"
                      className="account-action"
                      data-size="mini"
                      onClick={() => toggleHistory(item.report_id, true)}
                    >
                      重试
                    </button>
                  </div>
                )}
                {!reportHistoryLoading && !reportHistoryError && reportHistory.length === 0 && (
                  <div className="text-secondary">暂无处理记录</div>
                )}
              </div>
            )}
          </div>
        ))}
        {reports.length === 0 && !loadingReports && <div className="text-secondary">暂无报修记录</div>}
        {historyError && (
          <div className="error">
            <div>{historyError}</div>
            <button
              type="button"
              className="account-action"
              onClick={() => loadReports(true, 1, false)}
              disabled={loadingReports}
            >
              重试读取
            </button>
          </div>
        )}
        {reportsHasMore && (
          <button
            type="button"
            className="account-action"
            onClick={() => loadReports(false, reportsPage, reportsHasMore)}
            disabled={loadingReports}
          >
            加载更多
          </button>
        )}
        {loadingReports && <div className="text-secondary">正在读取报修进度…</div>}
      </div>
    </div>
  );
}
