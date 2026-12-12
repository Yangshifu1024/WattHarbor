import { PhoneOutlined, UserOutlined } from '@ant-design/icons';
import { Avatar, Button } from 'antd';
import axios from 'axios';
import { useCallback, useState } from 'react';
import { type ApiEnvelope, apiGet } from '../../api/client';
import { useMobileListPagination } from '../../hooks/useMobileListPagination';
import {
  type ChargeUser,
  chargeUserMoney,
  chargeUserName,
  chargeUserStatusTag,
  chargeUserTime,
} from '../../pages/chargeUsers/ChargeUserProfileDrawer';
import { isChargeUserID } from '../../utils/chargeUserID';
import { MobileCard, MobileCardList } from '../components/MobileCardList';
import { MobileCopyText } from '../components/MobileCopyText';
import { MobileStickyFilterBar } from '../components/MobileStickyFilterBar';
import { MobileChargeUserDetail } from './MobileChargeUserDetail';

interface ChargeUserPage {
  items: ChargeUser[];
  total: number;
  page: number;
  page_size: number;
}

/**
 * 移动端充电用户管理：
 * 支持手机号完整/片段搜索、用户 ID 一键复制（保留十进制字符串精度）、一键拨号（tel:）及全屏栈式用户档案。
 */
export default function MobileChargeUsers() {
  const [keywordInput, setKeywordInput] = useState('');
  const [keyword, setKeyword] = useState('');
  const [status, setStatus] = useState('');
  const [selectedUserID, setSelectedUserID] = useState<string | null>(null);

  const list = useMobileListPagination<ChargeUser>({
    getKey: (item) => item.id,
    errorFallback: '充电用户加载失败',
    deps: [keyword, status],
    fetchPage: useCallback(
      async (page, pageSize, signal) => {
        try {
          const result = await apiGet<ChargeUserPage>(
            '/api/v1/admin/users',
            { page, page_size: pageSize, keyword, status },
            signal,
          );
          if (
            !Array.isArray(result?.items)
            || result.items.some(
              (user) => !isChargeUserID(user.id) || (user.inviter_id != null && !isChargeUserID(user.inviter_id)),
            )
          ) {
            throw new Error('用户编号响应格式不正确，请重新读取');
          }
          return result;
        } catch (cause) {
          throw new Error(
            axios.isAxiosError<ApiEnvelope>(cause) || cause instanceof Error ? cause.message : '加载失败，请稍后重试',
          );
        }
      },
      [keyword, status],
    ),
  });

  return (
    <div>
      <MobileStickyFilterBar
        searchValue={keywordInput}
        searchPlaceholder="昵称、OpenID 或手机号片段"
        searchAriaLabel="关键词"
        onSearchChange={setKeywordInput}
        onSearchSubmit={(val) => setKeyword(val.trim())}
        pills={[
          { value: '', label: '全部' },
          { value: 'active', label: '正常' },
          { value: 'frozen', label: '已冻结' },
        ]}
        activePill={status}
        onPillChange={setStatus}
      />

      <MobileCardList
        items={list.items}
        total={list.total}
        loading={list.loading}
        loadingMore={list.loadingMore}
        refreshing={list.refreshing}
        error={list.error}
        errorTitle="充电用户加载失败"
        emptyText="当前条件下没有充电用户"
        unit="位"
        hasMore={list.hasMore}
        getKey={(item) => item.id}
        onRefresh={() => void list.refresh()}
        onLoadMore={() => void list.loadMore()}
        renderCard={(user) => (
          <MobileCard
            onClick={() => setSelectedUserID(user.id)}
            title={
              <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                <Avatar size={28} src={user.avatar_url || undefined} icon={<UserOutlined />} style={{ flexShrink: 0 }} />
                <span>{chargeUserName(user)}</span>
              </div>
            }
            status={chargeUserStatusTag(user.status)}
            fields={[
              { label: '用户 ID', value: <MobileCopyText text={user.id} label="用户 ID" /> },
              {
                label: '手机号',
                value: user.phone_bound ? <MobileCopyText text={user.phone} label="手机号" /> : '未绑定',
              },
              {
                label: '可用 / 冻结余额',
                value: user.frozen_cents
                  ? `${chargeUserMoney(user.balance_cents)}（冻结 ${chargeUserMoney(user.frozen_cents)}）`
                  : chargeUserMoney(user.balance_cents),
                tabular: true,
              },
              {
                label: '累计消费 / 订单',
                value: `${chargeUserMoney(user.total_cents)} · ${user.order_count} 笔`,
                tabular: true,
              },
            ]}
            footerLeft={`最近下单：${chargeUserTime(user.last_order_at)}`}
            actions={
              <>
                {user.phone_bound && (
                  <Button size="small" icon={<PhoneOutlined />} href={`tel:${user.phone}`}>
                    拨号
                  </Button>
                )}
                <Button size="small" type="primary" ghost onClick={() => setSelectedUserID(user.id)}>
                  档案
                </Button>
              </>
            }
          />
        )}
      />

      {selectedUserID && (
        <MobileChargeUserDetail
          userID={selectedUserID}
          depth={0}
          backLabel="返回用户"
          onClose={() => setSelectedUserID(null)}
        />
      )}
    </div>
  );
}
