import { useEffect } from 'react';
import { BrowserRouter, Navigate, Route, Routes, useLocation, useNavigate } from 'react-router-dom';
import { SessionProvider } from './api/SessionContext';
import { AnnouncementListPage } from './pages/AnnouncementListPage';
import { AvailableCouponsPage } from './pages/AvailableCouponsPage';
import { BillDetailPage } from './pages/BillDetailPage';
import { BillsListPage } from './pages/BillsListPage';
import { ChargeDetailPage } from './pages/ChargeDetailPage';
import { ChargeHistoryPage } from './pages/ChargeHistoryPage';
import { ChargingPage } from './pages/ChargingPage';
import { FaultPage } from './pages/FaultPage';
import { HomePage } from './pages/HomePage';
import { InvoiceApplyPage } from './pages/InvoiceApplyPage';
import { MyCouponsPage } from './pages/MyCouponsPage';
import { MyFeedbackPage } from './pages/MyFeedbackPage';
import { MyInvoicesPage } from './pages/MyInvoicesPage';
import { NearbyStationsPage } from './pages/NearbyStationsPage';
import { PhonePage } from './pages/PhonePage';
import { ProfilePage } from './pages/ProfilePage';
import { ScanPage } from './pages/ScanPage';
import { ScanResultPage } from './pages/ScanResultPage';
import { StationDetailPage } from './pages/StationDetailPage';
import { WalletCardsPage } from './pages/WalletCardsPage';
import { WalletPage } from './pages/WalletPage';
import { WalletRechargePage } from './pages/WalletRechargePage';
import { WalletRefundPage } from './pages/WalletRefundPage';
import { WalletTxnsPage } from './pages/WalletTxnsPage';

const LEGACY_REDIRECTS: Record<string, string> = {
  '/pages/index/index': '/',
  '/pages/scan/scan': '/scan',
  '/pages/scan-result/scan-result': '/scan-result',
  '/pages/charge/charging': '/charge/charging',
  '/pages/charge/history': '/charge/history',
  '/pages/charge/detail': '/charge/detail',
  '/pages/stations/nearby': '/stations/nearby',
  '/pages/stations/detail': '/stations/detail',
  '/pages/wallet/wallet': '/wallet',
  '/pages/wallet/refund': '/wallet/refund',
  '/pages/wallet/recharge': '/wallet/recharge',
  '/pages/wallet/txns': '/wallet/txns',
  '/pages/wallet/cards': '/wallet/cards',
  '/pages/bills/list': '/bills',
  '/pages/bills/detail': '/bills/detail',
  '/pages/coupons/my': '/coupons/my',
  '/pages/coupons/available': '/coupons/available',
  '/pages/invoice/apply': '/invoice/apply',
  '/pages/invoice/my': '/invoice/my',
  '/pages/profile/profile': '/profile',
  '/pages/profile/phone': '/profile/phone',
  '/pages/announcement/list': '/announcements',
  '/pages/dev/fault': '/fault',
  '/pages/feedback/my': '/feedback',
};

function LegacyRedirect({ to }: { to: string }) {
  const location = useLocation();
  return <Navigate to={`${to}${location.search}`} replace />;
}

/** 处理微信二维码或短链带入的 ?q= / ?scene= 参数，跳转到扫码结果页。 */
function ScanQueryGuard() {
  const location = useLocation();
  const navigate = useNavigate();

  useEffect(() => {
    const params = new URLSearchParams(location.search);
    const raw = params.get('q') || params.get('scene');
    if (raw) {
      navigate('/scan-result?code=' + encodeURIComponent(raw), { replace: true });
    }
  }, [location.search, navigate]);

  return null;
}

export function AppRoutes() {
  return (
    <>
      <ScanQueryGuard />
      <Routes>
        <Route path="/" element={<HomePage />} />
        <Route path="/scan" element={<ScanPage />} />
        <Route path="/scan-result" element={<ScanResultPage />} />
        <Route path="/charge/charging" element={<ChargingPage />} />
        <Route path="/charge/history" element={<ChargeHistoryPage />} />
        <Route path="/charge/detail" element={<ChargeDetailPage />} />
        <Route path="/charge/detail/:orderNo" element={<ChargeDetailPage />} />
        <Route path="/stations/nearby" element={<NearbyStationsPage />} />
        <Route path="/stations/detail" element={<StationDetailPage />} />
        <Route path="/stations/:id" element={<StationDetailPage />} />
        <Route path="/wallet" element={<WalletPage />} />
        <Route path="/wallet/recharge" element={<WalletRechargePage />} />
        <Route path="/wallet/refund" element={<WalletRefundPage />} />
        <Route path="/wallet/txns" element={<WalletTxnsPage />} />
        <Route path="/wallet/cards" element={<WalletCardsPage />} />
        <Route path="/bills" element={<BillsListPage />} />
        <Route path="/bills/detail" element={<BillDetailPage />} />
        <Route path="/bills/:id" element={<BillDetailPage />} />
        <Route path="/coupons/my" element={<MyCouponsPage />} />
        <Route path="/coupons/available" element={<AvailableCouponsPage />} />
        <Route path="/invoice/apply" element={<InvoiceApplyPage />} />
        <Route path="/invoice/my" element={<MyInvoicesPage />} />
        <Route path="/profile" element={<ProfilePage />} />
        <Route path="/profile/phone" element={<PhonePage />} />
        <Route path="/announcements" element={<AnnouncementListPage />} />
        <Route path="/fault" element={<FaultPage />} />
        <Route path="/feedback" element={<MyFeedbackPage />} />
        {Object.entries(LEGACY_REDIRECTS).map(([legacy, target]) => (
          <Route key={legacy} path={legacy} element={<LegacyRedirect to={target} />} />
        ))}
        <Route path="*" element={<Navigate to="/" replace />} />
      </Routes>
    </>
  );
}

export function App() {
  const rawBase = import.meta.env.BASE_URL || '/';
  const basename = rawBase === '/' ? undefined : rawBase.replace(/\/$/, '');
  return (
    <SessionProvider>
      <BrowserRouter basename={basename}>
        <AppRoutes />
      </BrowserRouter>
    </SessionProvider>
  );
}
