import { Alert, Button, Descriptions, Segmented, Spin, Tag, Typography } from 'antd';
import { EyeOutlined, PhoneOutlined } from '@ant-design/icons';
import { useCallback, useEffect, useRef, useState } from 'react';
import { adminSession, http, type ApiEnvelope } from '../../api/client';
import { ADMIN_SESSION_EVENT, readAdminProfile } from '../../api/session';
import { LoadError } from '../../components/LoadError';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import {
  type ChargeUser,
  chargeUserMoney,
  chargeUserName,
  chargeUserStatusTag,
  chargeUserTime,
} from '../../pages/chargeUsers/ChargeUserProfileDrawer';
import { businessStatusInfo, paymentStatusInfo, refundedAmount } from '../../pages/orders/presentation';
import { isChargeUserID } from '../../utils/chargeUserID';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileDetailView } from '../components/MobileDetailView';
import { MobileOrderDetail } from './MobileOrderDetail';

interface ChargeUserOrder {
  order_id: number;
  order_no: string;
  device_id: string;
  station_id: number | null;
  business_status: string;
  payment_status: string;
  total_cents: number | null;
  created_at: string;
  started_at: string | null;
}

interface ChargeUserDetail extends ChargeUser {
  wallet_status: string;
  recent_orders: ChargeUserOrder[];
  coupon_granted: number;
  coupon_unused: number;
  fault_reports: number;
}

const walletStatuses: Record<string, string> = { active: '正常', frozen: '已冻结' };
const rechargeMethods: Record<string, string> = { wechat: '微信支付', balance: '余额支付' };

interface UserRecharge {
  payment_order_id: number;
  order_no: string;
  user_id: string;
  biz_type: 'wallet_recharge';
  pay_method: string;
  status: string;
  payment_status: string;
  total_cents: number;
  paid_cents: number;
  refunded_cents: number;
  paid_at: string | null;
  created_at: string;
}

interface UserRechargePage {
  items: UserRecharge[];
  total: number;
  page: number;
  page_size: number;
}

/** 移动端用户余额充值记录卡片流，替代桌面端宽表格避免窄屏截断。 */
function MobileChargeUserRecharges({ userID }: { userID: string }) {
  const epochRef = useRef(adminSession.epoch());
  const [sessionChanged, setSessionChanged] = useState(false);

  useEffect(() => {
    const check = () => {
      if (epochRef.current !== adminSession.epoch()) setSessionChanged(true);
    };
    window.addEventListener(ADMIN_SESSION_EVENT, check);
    window.addEventListener('storage', check);
    return () => {
      window.removeEventListener(ADMIN_SESSION_EVENT, check);
      window.removeEventListener('storage', check);
    };
  }, []);

  const list = useMobileListPagination<UserRecharge>({
    enabled: !sessionChanged,
    getKey: (item) => item.order_no,
    errorFallback: '余额记录读取失败，请稍后重试',
    deps: [userID],
    fetchPage: useCallback(
      async (page, pageSize, signal) => {
        const reqCfg = { signal, params: { page, page_size: pageSize }, sessionEpoch: epochRef.current };
        const response = await http.get<ApiEnvelope<UserRechargePage>>(
          `/api/v1/admin/users/${userID}/recharges`,
          reqCfg as never,
        );
        const result = response.data.data;
        if (
          !result
          || !Array.isArray(result.items)
          || result.items.some((row) => row.user_id !== userID || row.biz_type !== 'wallet_recharge')
        ) {
          throw new Error('余额记录响应不完整，请重新读取');
        }
        return result;
      },
      [userID],
    ),
  });

  if (sessionChanged) return null;

  return (
    <MobileCardList
      items={list.items}
      total={list.total}
      loading={list.loading}
      loadingMore={list.loadingMore}
      refreshing={list.refreshing}
      error={list.error}
      errorTitle="余额记录加载失败"
      emptyText="暂无余额充值记录"
      unit="笔"
      hasMore={list.hasMore}
      getKey={(item) => item.order_no}
      onRefresh={() => void list.refresh()}
      onLoadMore={() => void list.loadMore()}
      renderCard={(row) => {
        const pay = paymentStatusInfo({ payment_status: row.payment_status, payment_order_status: row.status });
        return (
          <MobileCard
            title={<MobileCopyText text={row.order_no} label="充值单号" />}
            status={<Tag color={pay.color}>{pay.label}</Tag>}
            fields={[
              { label: '支付方式', value: rechargeMethods[row.pay_method] || row.pay_method || '—' },
              {
                label: '应付 / 实付',
                value: `${refundedAmount(row.total_cents)} / ${refundedAmount(row.paid_cents)}`,
                tabular: true,
              },
              ...(row.refunded_cents > 0
                ? [{ label: '已退款', value: refundedAmount(row.refunded_cents), tabular: true }]
                : []),
            ]}
            footerLeft={`支付时间：${row.paid_at ? chargeUserTime(row.paid_at) : chargeUserTime(row.created_at)}`}
          />
        );
      }}
    />
  );
}

const cachedCanReadOrders = () => {
  const permissions = readAdminProfile()?.permissions;
  return Array.isArray(permissions) && permissions.includes('order.read');
};

/**
 * 移动端全屏栈式充电用户档案：
 * 支持「基础信息 / 余额记录 / 最近订单」分段切换，订单点击在同一栈内推入订单详情避免双层遮罩。
 */
export function MobileChargeUserDetail({
  userID,
  depth = 0,
  backLabel = '返回',
  onClose,
}: {
  userID: string;
  depth?: number;
  backLabel?: string;
  onClose: () => void;
}) {
  const [detail, setDetail] = useState<ChargeUserDetail | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [reload, setReload] = useState(0);
  const [tab, setTab] = useState<'account' | 'recharges' | 'orders'>('account');
  const [selectedOrderID, setSelectedOrderID] = useState<number | null>(null);
  const [canReadOrders, setCanReadOrders] = useState(cachedCanReadOrders);
  const closeRef = useRef(onClose);

  useEffect(() => {
    closeRef.current = onClose;
  }, [onClose]);

  useEffect(() => {
    const updatePermissions = () => {
      const allowed = cachedCanReadOrders();
      setCanReadOrders(allowed);
      if (!allowed) setSelectedOrderID(null);
    };
    window.addEventListener(ADMIN_SESSION_EVENT, updatePermissions);
    window.addEventListener('storage', updatePermissions);
    return () => {
      window.removeEventListener(ADMIN_SESSION_EVENT, updatePermissions);
      window.removeEventListener('storage', updatePermissions);
    };
  }, []);

  useEffect(() => {
    if (!isChargeUserID(userID)) return;
    const controller = new AbortController();
    const epoch = adminSession.epoch();
    const current = () => !controller.signal.aborted && epoch === adminSession.epoch();
    const closeExpired = () => {
      if (epoch !== adminSession.epoch()) {
        controller.abort();
        setSelectedOrderID(null);
        closeRef.current();
      }
    };
    window.addEventListener(ADMIN_SESSION_EVENT, closeExpired);
    window.addEventListener('storage', closeExpired);

    const reqConfig = { signal: controller.signal, sessionEpoch: epoch };
    void http
      .get<ApiEnvelope<ChargeUserDetail>>(`/api/v1/admin/users/${userID}`, reqConfig)
      .then((response) => {
        if (!current()) return;
        const next = response.data.data;
        if (!next || next.id !== userID || (next.inviter_id != null && !isChargeUserID(next.inviter_id))) {
          throw new Error('用户档案响应不完整，请重新读取');
        }
        setDetail(next);
        setError('');
        setLoading(false);
      })
      .catch((cause) => {
        if (current()) {
          setError(cause instanceof Error ? cause.message : '加载失败，请稍后重试');
          setLoading(false);
        }
      });

    return () => {
      controller.abort();
      window.removeEventListener(ADMIN_SESSION_EVENT, closeExpired);
      window.removeEventListener('storage', closeExpired);
    };
  }, [userID, reload]);

  const invalidID = !isChargeUserID(userID);

  return (
    <>
      <MobileDetailView
        open
        depth={depth}
        onBack={() => {
          setSelectedOrderID(null);
          onClose();
        }}
        backLabel={backLabel}
        title={detail ? chargeUserName(detail) : '用户档案'}
      >
        {invalidID ? (
          <Alert type="error" showIcon message="用户编号格式不正确，请重新打开档案" />
        ) : loading && !detail ? (
          <div className="wh-mob-card" style={{ textAlign: 'center', padding: 32 }}>
            <Spin />
          </div>
        ) : null}

        {error && (
          <LoadError
            title="档案加载失败"
            detail={error}
            onRetry={() => {
              setLoading(true);
              setReload((v) => v + 1);
            }}
          />
        )}

        {detail && (
          <>
            <div style={{ marginBottom: 10 }}>
              <Segmented
                block
                value={tab}
                onChange={(val) => setTab(val as typeof tab)}
                options={[
                  { label: '基础信息', value: 'account' },
                  { label: '余额记录', value: 'recharges' },
                  { label: `最近订单(${detail.recent_orders.length})`, value: 'orders' },
                ]}
              />
            </div>

            {tab === 'account' && (
              <div style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
                <div className="wh-mob-card">
                  <Descriptions
                    title="账号信息"
                    bordered
                    size="small"
                    column={1}
                    items={[
                      { key: 'id', label: '用户 ID', children: <MobileCopyText text={detail.id} label="用户 ID" /> },
                      { key: 'status', label: '账号状态', children: chargeUserStatusTag(detail.status) },
                      {
                        key: 'phone',
                        label: '手机号',
                        children: detail.phone_bound ? (
                          <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
                            <MobileCopyText text={detail.phone} label="手机号" />
                            <Button size="small" icon={<PhoneOutlined />} href={`tel:${detail.phone}`}>
                              拨打
                            </Button>
                          </div>
                        ) : (
                          <Typography.Text type="secondary">未绑定</Typography.Text>
                        ),
                      },
                      { key: 'openid', label: 'OpenID', children: <MobileCopyText text={detail.openid} label="OpenID" /> },
                      { key: 'first', label: '注册时间', children: chargeUserTime(detail.first_seen_at) },
                      { key: 'last', label: '最后登录', children: chargeUserTime(detail.last_login_at) },
                    ]}
                  />
                </div>
                <div className="wh-mob-card">
                  <Descriptions
                    title="钱包与消费"
                    bordered
                    size="small"
                    column={1}
                    items={[
                      { key: 'balance', label: '可用余额', children: chargeUserMoney(detail.balance_cents) },
                      { key: 'wallet', label: '钱包状态', children: walletStatuses[detail.wallet_status] || detail.wallet_status },
                      { key: 'frozen', label: '冻结金额', children: chargeUserMoney(detail.frozen_cents) },
                      { key: 'orders', label: '历史订单', children: `${detail.order_count} 笔` },
                      { key: 'total', label: '累计消费', children: chargeUserMoney(detail.total_cents) },
                      { key: 'coupon', label: '优惠券', children: `发放 ${detail.coupon_granted} 张 · 未用 ${detail.coupon_unused} 张` },
                      { key: 'fault', label: '报障单', children: `${detail.fault_reports} 单` },
                    ]}
                  />
                </div>
              </div>
            )}

            {tab === 'recharges' && (
              <MobileChargeUserRecharges key={detail.id} userID={detail.id} />
            )}

            {tab === 'orders' && (
              <div className="wh-mob-card-stack">
                {detail.recent_orders.length === 0 ? (
                  <div className="wh-mob-card">
                    <Typography.Text type="secondary">暂无历史订单</Typography.Text>
                  </div>
                ) : (
                  detail.recent_orders.map((row) => {
                    const biz = businessStatusInfo(row);
                    const pay = paymentStatusInfo(row);
                    return (
                      <MobileCard
                        key={row.order_id}
                        title={<MobileCopyText text={row.order_no} label="订单号" />}
                        status={
                          <div style={{ display: 'flex', gap: 4 }}>
                            <Tag color={biz.color}>{biz.label}</Tag>
                            <Tag color={pay.color}>{pay.label}</Tag>
                          </div>
                        }
                        fields={[
                          { label: '设备编号', value: row.device_id },
                          { label: '订单金额', value: row.total_cents == null ? '待结算' : chargeUserMoney(row.total_cents), tabular: true },
                        ]}
                        footerLeft={chargeUserTime(row.created_at)}
                        actions={
                          canReadOrders && (
                            <Button
                              size="small"
                              icon={<EyeOutlined />}
                              onClick={() => setSelectedOrderID(row.order_id)}
                            >
                              查看订单
                            </Button>
                          )
                        }
                      />
                    );
                  })
                )}
              </div>
            )}
          </>
        )}
      </MobileDetailView>

      {selectedOrderID != null && canReadOrders && (
        <MobileOrderDetail
          orderID={selectedOrderID}
          depth={depth + 1}
          backLabel="返回用户"
          onClose={() => setSelectedOrderID(null)}
          onChanged={() => setReload((v) => v + 1)}
        />
      )}
    </>
  );
}
