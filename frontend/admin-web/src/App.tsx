import { Suspense, lazy, type ReactElement } from 'react';
import { Routes, Route, Navigate, useLocation, useNavigate } from 'react-router-dom';
import { Button, Result, Spin } from 'antd';
import LoginPage from './pages/Login';
import MainLayout from './layouts/MainLayout';
import { AdminSessionProvider, useAdminSession } from './context/AdminSessionContext';
import { useAdminViewport } from './context/AdminViewportContext';
import { holdsPermission } from './utils/adminPermissions';
import { DASHBOARD_NAV, NAV_LINKS, resolveDefaultPath } from './routes/navConfig';

const DashboardPage = lazy(() => import('./pages/Dashboard'));
const OrdersPage = lazy(() => import('./pages/Orders'));
const PaymentOrdersPage = lazy(() => import('./pages/PaymentOrders'));
const SecurityPage = lazy(() => import('./pages/Security'));
const ChargeUsersPage = lazy(() => import('./pages/ChargeUsers'));
const DevicesPage = lazy(() => import('./pages/Devices'));
const DeviceParamTemplatesPage = lazy(() => import('./pages/DeviceParamTemplates'));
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

const MobileHubPage = lazy(() => import('./mobile/pages/MobileHub'));
const MobileSecurityPage = lazy(() => import('./mobile/pages/MobileSecurity'));
const MobileDashboardPage = lazy(() => import('./mobile/pages/MobileDashboard'));
const MobileAlertsPage = lazy(() => import('./mobile/pages/MobileAlerts'));
const MobileDevicesPage = lazy(() => import('./mobile/pages/MobileDevices'));
const MobileDeviceParamTemplatesPage = lazy(() => import('./mobile/pages/MobileDeviceParamTemplates'));
const MobileStationsPage = lazy(() => import('./mobile/pages/MobileStations'));
const MobileOrdersPage = lazy(() => import('./mobile/pages/MobileOrders'));
const MobilePaymentOrdersPage = lazy(() => import('./mobile/pages/MobilePaymentOrders'));
const MobileCaseworkPage = lazy(() => import('./mobile/pages/MobileCasework'));
const MobileChargeUsersPage = lazy(() => import('./mobile/pages/MobileChargeUsers'));
const MobileBillingPage = lazy(() => import('./mobile/pages/MobileBilling'));
const MobileTemplatesPage = lazy(() => import('./mobile/pages/MobileTemplates'));
const MobileInsuranceSettingsPage = lazy(() => import('./mobile/pages/MobileInsuranceSettings'));
const MobileOnlineCardsPage = lazy(() => import('./mobile/pages/MobileOnlineCards'));
const MobileCouponsPage = lazy(() => import('./mobile/pages/MobileCoupons'));
const MobileAnnouncementsPage = lazy(() => import('./mobile/pages/MobileAnnouncements'));
const MobileExportsPage = lazy(() => import('./mobile/pages/MobileExports'));
const MobileVendorsPage = lazy(() => import('./mobile/pages/MobileVendors'));
const MobileAdminUsersPage = lazy(() => import('./mobile/pages/MobileAdminUsers'));
const MobileRolesPage = lazy(() => import('./mobile/pages/MobileRoles'));
const MobileAuditLogsPage = lazy(() => import('./mobile/pages/MobileAuditLogs'));
const MobileDiagnosticsPage = lazy(() => import('./mobile/pages/MobileDiagnostics'));

const routeFallback = (
  <div style={{ padding: 64, textAlign: 'center' }}>
    <Spin size="large" />
  </div>
);

const lazyRoute = (element: ReactElement) => (
  <Suspense fallback={routeFallback}>{element}</Suspense>
);

/** 根据当前视图形态分流桌面页面与懒加载移动页面，桌面访问零额外移动 chunk 开销。 */
function DualPage({
  desktop,
  mobile,
}: {
  desktop: ReactElement;
  mobile?: ReactElement;
}) {
  const { isMobileView } = useAdminViewport();
  return lazyRoute(isMobileView && mobile ? mobile : desktop);
}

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
  return <DualPage desktop={<DashboardPage />} mobile={<MobileDashboardPage />} />;
}

function MoreEntry() {
  const { isMobileView } = useAdminViewport();
  const { permissions } = useAdminSession();
  if (!isMobileView) {
    return <Navigate to={resolveDefaultPath(permissions)} replace />;
  }
  return lazyRoute(<MobileHubPage />);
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
          <Route path="more" element={<MoreEntry />} />
          <Route path="orders" element={withPermission('/orders', <DualPage desktop={<OrdersPage />} mobile={<MobileOrdersPage />} />)} />
          <Route path="payment-orders" element={withPermission('/payment-orders', <DualPage desktop={<PaymentOrdersPage />} mobile={<MobilePaymentOrdersPage />} />)} />
          <Route path="security" element={<DualPage desktop={<SecurityPage />} mobile={<MobileSecurityPage />} />} />
          <Route path="users" element={withPermission('/users', <DualPage desktop={<ChargeUsersPage />} mobile={<MobileChargeUsersPage />} />)} />
          <Route path="online-cards" element={withPermission('/online-cards', <DualPage desktop={<OnlineCards />} mobile={<MobileOnlineCardsPage />} />)} />
          <Route path="devices" element={withPermission('/devices', <DualPage desktop={<DevicesPage />} mobile={<MobileDevicesPage />} />)} />
          <Route path="device-param-templates" element={withPermission('/device-param-templates', <DualPage desktop={<DeviceParamTemplatesPage />} mobile={<MobileDeviceParamTemplatesPage />} />)} />
          <Route path="vendors" element={withPermission('/vendors', <DualPage desktop={<VendorsPage />} mobile={<MobileVendorsPage />} />)} />
          <Route path="stations" element={withPermission('/stations', <DualPage desktop={<StationsPage />} mobile={<MobileStationsPage />} />)} />
          <Route path="templates" element={withPermission('/templates', <DualPage desktop={<TemplatesPage />} mobile={<MobileTemplatesPage />} />)} />
          <Route path="insurance-settings" element={withPermission('/insurance-settings', <DualPage desktop={<InsuranceSettingsPage />} mobile={<MobileInsuranceSettingsPage />} />)} />
          <Route path="pricing-templates" element={<Navigate to="/templates" replace />} />
          <Route path="package-templates" element={<Navigate to="/templates" replace />} />

          <Route path="admin-users" element={withPermission('/admin-users', <DualPage desktop={<UsersPage />} mobile={<MobileAdminUsersPage />} />)} />
          <Route path="roles" element={withPermission('/roles', <DualPage desktop={<RolesPage />} mobile={<MobileRolesPage />} />)} />
          <Route path="alerts" element={withPermission('/alerts', <DualPage desktop={<AlertsPage />} mobile={<MobileAlertsPage />} />)} />
          <Route path="exports" element={withPermission('/exports', <DualPage desktop={<ExportsPage />} mobile={<MobileExportsPage />} />)} />
          <Route path="audit-logs" element={withPermission('/audit-logs', <DualPage desktop={<AuditLogsPage />} mobile={<MobileAuditLogsPage />} />)} />
          <Route path="diagnostics" element={withPermission('/diagnostics', <DualPage desktop={<DiagnosticsPage />} mobile={<MobileDiagnosticsPage />} />)} />
          <Route path="coupons" element={withPermission('/coupons', <DualPage desktop={<CouponsPage />} mobile={<MobileCouponsPage />} />)} />
          <Route path="billing" element={withPermission('/billing', <DualPage desktop={<BillingPage />} mobile={<MobileBillingPage />} />)} />
          <Route path="announcements" element={withPermission('/announcements', <DualPage desktop={<AnnouncementsPage />} mobile={<MobileAnnouncementsPage />} />)} />
          <Route path="casework" element={withPermission('/casework', <DualPage desktop={<CaseworkPage />} mobile={<MobileCaseworkPage />} />)} />
          <Route path="*" element={<Navigate to="/" replace />} />
        </Route>
      </Routes>
    </AdminSessionProvider>
  );
}
