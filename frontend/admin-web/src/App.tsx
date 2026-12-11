import { Suspense, lazy, type ReactElement } from 'react';
import { Routes, Route, Navigate, useLocation, useNavigate } from 'react-router-dom';
import { Button, Result, Spin } from 'antd';
import LoginPage from './pages/Login';
import MainLayout from './layouts/MainLayout';
import { AdminSessionProvider, useAdminSession } from './context/AdminSessionContext';
import { holdsPermission } from './utils/adminPermissions';
import { DASHBOARD_NAV, NAV_LINKS, resolveDefaultPath } from './routes/navConfig';

const DashboardPage = lazy(() => import('./pages/Dashboard'));
const OrdersPage = lazy(() => import('./pages/Orders'));
const PaymentOrdersPage = lazy(() => import('./pages/PaymentOrders'));
const SecurityPage = lazy(() => import('./pages/Security'));
const ChargeUsersPage = lazy(() => import('./pages/ChargeUsers'));
const DevicesPage = lazy(() => import('./pages/Devices'));
const VendorsPage = lazy(() => import('./pages/Vendors'));
const StationsPage = lazy(() => import('./pages/Stations'));
const UsersPage = lazy(() => import('./pages/Users'));
const RolesPage = lazy(() => import('./pages/Roles'));
const AlertsPage = lazy(() => import('./pages/Alerts'));
const CouponsPage = lazy(() => import('./pages/Coupons'));
const BillingPage = lazy(() => import('./pages/Billing'));
const AnnouncementsPage = lazy(() => import('./pages/Announcements'));
const CaseworkPage = lazy(() => import('./pages/Casework'));
const ExportsPage = lazy(() => import('./pages/Exports'));
const AuditLogsPage = lazy(() => import('./pages/AuditLogs'));
const DiagnosticsPage = lazy(() => import('./pages/Diagnostics'));
const TemplatesPage = lazy(() => import('./pages/Templates'));
const OnlineCards = lazy(() => import('./pages/OnlineCards'));
const InsuranceSettingsPage = lazy(() => import('./pages/InsuranceSettings'));

const routeFallback = (
  <div style={{ padding: 64, textAlign: 'center' }}>
    <Spin size="large" />
  </div>
);

const lazyRoute = (element: ReactElement) => (
  <Suspense fallback={routeFallback}>{element}</Suspense>
);

function RequireAuth({ children }: { children: ReactElement }) {
  const location = useLocation();
  const { token } = useAdminSession();
  if (!token) return <Navigate to="/login" state={{ from: location }} replace />;
  return children;
}

function RequirePermission({
  permission,
  children,
}: {
  permission: string | readonly string[];
  children: ReactElement;
}) {
  const navigate = useNavigate();
  const { permissions } = useAdminSession();
  if (!holdsPermission(permissions, permission)) {
    const fallback = resolveDefaultPath(permissions);
    return (
      <div className="page-container">
        <Result
          status="403"
          title="无访问权限"
          subTitle="当前账号缺少访问此页面的权限，请联系管理员调整角色或返回有权限的页面。"
          extra={(
            <Button type="primary" onClick={() => navigate(fallback, { replace: true })}>
              返回可访问页面
            </Button>
          )}
        />
      </div>
    );
  }
  return children;
}

function DashboardEntry() {
  const { permissions } = useAdminSession();
  if (!holdsPermission(permissions, DASHBOARD_NAV.permission)) {
    return <Navigate to={resolveDefaultPath(permissions)} replace />;
  }
  return <DashboardPage />;
}

const routePermission = (path: string): string | readonly string[] => {
  const link = NAV_LINKS.find((item) => item.key === path);
  if (!link) throw new Error(`未找到路由权限配置: ${path}`);
  return link.permission;
};

const withPermission = (path: string, element: ReactElement) => (
  <RequirePermission permission={routePermission(path)}>{lazyRoute(element)}</RequirePermission>
);

export default function App() {
  return (
    <AdminSessionProvider>
      <Routes>
        <Route path="/login" element={<LoginPage />} />
        <Route path="/" element={<RequireAuth><MainLayout /></RequireAuth>}>
          <Route index element={lazyRoute(<DashboardEntry />)} />
          <Route path="orders" element={withPermission('/orders', <OrdersPage />)} />
          <Route path="payment-orders" element={withPermission('/payment-orders', <PaymentOrdersPage />)} />
          <Route path="security" element={lazyRoute(<SecurityPage />)} />
          <Route path="users" element={withPermission('/users', <ChargeUsersPage />)} />
          <Route path="online-cards" element={withPermission('/online-cards', <OnlineCards />)} />
          <Route path="devices" element={withPermission('/devices', <DevicesPage />)} />
          <Route path="vendors" element={withPermission('/vendors', <VendorsPage />)} />
          <Route path="stations" element={withPermission('/stations', <StationsPage />)} />
          <Route path="templates" element={withPermission('/templates', <TemplatesPage />)} />
          <Route path="insurance-settings" element={withPermission('/insurance-settings', <InsuranceSettingsPage />)} />
          <Route path="pricing-templates" element={<Navigate to="/templates" replace />} />
          <Route path="package-templates" element={<Navigate to="/templates" replace />} />

          <Route path="admin-users" element={withPermission('/admin-users', <UsersPage />)} />
          <Route path="roles" element={withPermission('/roles', <RolesPage />)} />
          <Route path="alerts" element={withPermission('/alerts', <AlertsPage />)} />
          <Route path="exports" element={withPermission('/exports', <ExportsPage />)} />
          <Route path="audit-logs" element={withPermission('/audit-logs', <AuditLogsPage />)} />
          <Route path="diagnostics" element={withPermission('/diagnostics', <DiagnosticsPage />)} />
          <Route path="coupons" element={withPermission('/coupons', <CouponsPage />)} />
          <Route path="billing" element={withPermission('/billing', <BillingPage />)} />
          <Route path="announcements" element={withPermission('/announcements', <AnnouncementsPage />)} />
          <Route path="casework" element={withPermission('/casework', <CaseworkPage />)} />
          <Route path="*" element={<Navigate to="/" replace />} />
        </Route>
      </Routes>
    </AdminSessionProvider>
  );
}
