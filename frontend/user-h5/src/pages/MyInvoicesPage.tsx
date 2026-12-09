import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { session } from '../api/session';
import { useSession } from '../api/SessionContext';
import { LoginGate, PageHeader } from '../components/Header';

const labels: Record<string, string> = {
  pending: '待审核',
  approved: '已通过',
  rejected: '已拒绝',
  issued: '已开具',
  failed: '处理失败',
};

function view(item: any) {
  return {
    ...item,
    amountText: (item.total_cents / 100).toFixed(2),
    statusText: labels[item.review_status] || item.review_status,
    createdText: item.created_at ? new Date(item.created_at).toLocaleString() : '—',
  };
}

export function MyInvoicesPage() {
  const navigate = useNavigate();
  const { token, generation: sessionGen } = useSession();

  const [items, setItems] = useState<any[]>([]);
  const [page, setPage] = useState(0);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [needsLogin, setNeedsLogin] = useState(false);

  const generationRef = useRef(0);
  const mountedRef = useRef(true);
  const pageSize = 50;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current++;
    };
  }, []);

  const load = useCallback(
    async (reset = true, currentPage = page) => {
      const generation = ++generationRef.current;
      if (!session.token) {
        setItems([]);
        setPage(0);
        setLoading(false);
        setNeedsLogin(true);
        setError('');
        return;
      }
      const targetPage = reset ? 1 : currentPage + 1;
      setLoading(true);
      setError('');
      setNeedsLogin(false);
      if (reset) {
        setItems([]);
        setPage(0);
      }
      try {
        const result = await session.request('GET', '/user/invoice/my', {
          page: targetPage,
          page_size: pageSize,
        });
        if (!mountedRef.current || generation !== generationRef.current) return;
        if (!result || !Array.isArray(result.items)) throw new Error('发票列表响应异常');
        const rows = result.items.map(view);
        setItems((prev) => (reset ? rows : prev.concat(rows)));
        setPage(targetPage);
      } catch (e) {
        if (mountedRef.current && generation === generationRef.current) {
          setError((e as Error).message || '发票列表读取失败');
          setNeedsLogin(!session.token);
        }
      } finally {
        if (mountedRef.current && generation === generationRef.current) {
          setLoading(false);
        }
      }
    },
    [page],
  );

  useEffect(() => {
    load(true, 0);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [token, sessionGen]);

  async function handleLogin() {
    try {
      await session.login();
      if (mountedRef.current) await load(true, 0);
    } catch (e) {
      if (mountedRef.current) setError((e as Error).message || '登录失败');
    }
  }

  async function copyInvoiceUrl(url: string) {
    if (!url || !url.startsWith('https://')) {
      setError('发票文件链接无效');
      return;
    }
    try {
      await navigator.clipboard?.writeText(url);
      setNotice('发票链接已复制');
    } catch {
      setNotice(`发票链接：${url}`);
    }
  }

  return (
    <div className="container account-page">
      <PageHeader title="我的发票" />
      {needsLogin && (
        <LoginGate desc="登录后查看或申请充电电子发票" actionLabel="登录查看发票" onLogin={handleLogin} />
      )}
      {!needsLogin && (
        <button
          type="button"
          className="account-action"
          data-variant="primary"
          onClick={() => navigate('/invoice/apply')}
        >
          申请发票
        </button>
      )}
      {notice && <div className="card success">{notice}</div>}
      {items.map((item, index) => {
        const tone =
          item?.review_status === 'issued' || item?.review_status === 'approved'
            ? 'tag-green'
            : item?.review_status === 'rejected' || item?.review_status === 'failed'
              ? 'tag-red'
              : 'tag-orange';
        return (
          <div className="card invoice-record" key={String(item?.invoice_no ?? index)}>
            <div className="row">
              <div className="title" style={{ marginBottom: 4 }}>{item?.title}</div>
              <div className={`tag ${tone}`}>{item?.statusText}</div>
            </div>
            <div className="kv-row" style={{ paddingBottom: 0 }}>
              <span>金额 ¥{item?.amountText} · {item?.biz_type === 'charge' ? '充电订单' : item?.biz_type}</span>
              <span className="text-secondary">{item?.createdText}</span>
            </div>
            <div className="text-secondary" style={{ fontSize: 12, marginTop: 2 }}>{item?.invoice_no}</div>
            {item?.reject_reason && <div className="error" style={{ marginTop: 4 }}>拒绝原因：{item?.reject_reason}</div>}
            {item?.invoice_url && (
              <button
                type="button"
                className="account-action"
                data-size="mini"
                onClick={() => copyInvoiceUrl(item.invoice_url)}
              >
                复制发票链接
              </button>
            )}
          </div>
        );
      })}
      {loading && <div className="card">正在读取发票记录…</div>}
      {error && (
        <div className="card error">
          <div>{error}</div>
          <button type="button" className="account-action" onClick={() => load(true, 0)} disabled={loading}>
            重试
          </button>
        </div>
      )}
      {!loading && !items.length && !needsLogin && !error && <div className="card">暂无发票申请记录</div>}
      {items.length > 0 && items.length === page * pageSize && !loading && (
        <button type="button" className="account-action" onClick={() => load(false, page)}>
          加载更多
        </button>
      )}
    </div>
  );
}
