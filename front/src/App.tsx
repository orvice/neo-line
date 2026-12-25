import { Navigate, Route, Routes, useLocation } from "react-router-dom"
import type { ReactElement } from "react"

import { useAuth } from "./lib/auth"
import { Layout } from "./components/layout"
import { LoginPage } from "./pages/login"
import { StatusPage } from "./pages/status"
import { DashboardPage } from "./pages/dashboard"
import { ServersPage } from "./pages/servers"
import { ServerDetailPage } from "./pages/server-detail"
import { MonitorDetailPage } from "./pages/monitor-detail"
import { MonitorGroupsPage } from "./pages/monitor-groups"
import { MonitorGroupDetailPage } from "./pages/monitor-group-detail"
import { NotifyGroupsPage } from "./pages/notify-groups"
import { DNSProviderAccountsPage } from "./pages/dns-provider-accounts"
import { CertificateIssuersPage } from "./pages/certificate-issuers"
import { ManagedCertificatesPage } from "./pages/managed-certificates"
import { ManagedCertificateDetailPage } from "./pages/managed-certificate-detail"
import { SettingsPage } from "./pages/settings"
import { McpPage } from "./pages/mcp"
import { AuditLogsPage } from "./pages/audit-logs"
import { KubernetesPage } from "./pages/kubernetes"
import { KubernetesDetailPage } from "./pages/kubernetes-detail"
import { KubernetesClustersPage } from "./pages/kubernetes-clusters"

function LoadingScreen() {
  return (
    <div className="flex min-h-[100dvh] items-center justify-center text-muted-foreground">
      加载中…
    </div>
  )
}

function RequireAuth({ children }: { children: ReactElement }) {
  const { user } = useAuth()
  const location = useLocation()
  if (!user) {
    return <Navigate to="/login" replace state={{ from: location.pathname }} />
  }
  return children
}

export function App() {
  const { loading } = useAuth()
  if (loading) return <LoadingScreen />

  return (
    <Routes>
      <Route path="/login" element={<LoginPage />} />
      <Route element={<Layout />}>
        <Route path="/" element={<StatusPage />} />
        <Route
          path="/dashboard"
          element={
            <RequireAuth>
              <DashboardPage />
            </RequireAuth>
          }
        />
        <Route
          path="/servers"
          element={
            <RequireAuth>
              <ServersPage />
            </RequireAuth>
          }
        />
        <Route
          path="/servers/:serverId"
          element={
            <RequireAuth>
              <ServerDetailPage />
            </RequireAuth>
          }
        />
        <Route
          path="/servers/:serverId/monitors/:monitorId"
          element={
            <RequireAuth>
              <MonitorDetailPage />
            </RequireAuth>
          }
        />
        <Route
          path="/monitor-groups"
          element={
            <RequireAuth>
              <MonitorGroupsPage />
            </RequireAuth>
          }
        />
        <Route
          path="/monitor-groups/:groupId"
          element={
            <RequireAuth>
              <MonitorGroupDetailPage />
            </RequireAuth>
          }
        />
        <Route
          path="/notify-groups"
          element={
            <RequireAuth>
              <NotifyGroupsPage />
            </RequireAuth>
          }
        />
        <Route
          path="/certificates/managed"
          element={
            <RequireAuth>
              <ManagedCertificatesPage />
            </RequireAuth>
          }
        />
        <Route
          path="/certificates/managed/:certId"
          element={
            <RequireAuth>
              <ManagedCertificateDetailPage />
            </RequireAuth>
          }
        />
        <Route
          path="/certificates/issuers"
          element={
            <RequireAuth>
              <CertificateIssuersPage />
            </RequireAuth>
          }
        />
        <Route
          path="/certificates/dns-accounts"
          element={
            <RequireAuth>
              <DNSProviderAccountsPage />
            </RequireAuth>
          }
        />
        <Route
          path="/mcp"
          element={
            <RequireAuth>
              <McpPage />
            </RequireAuth>
          }
        />
        <Route
          path="/audit-logs"
          element={
            <RequireAuth>
              <AuditLogsPage />
            </RequireAuth>
          }
        />
        {/* The Kubernetes browser keeps its target in the URL: a cluster, a kind
            and a name, with the namespace as a query parameter. Refreshing or
            sharing a link reopens the same view, and switching clusters is a
            navigation so the previous cluster's namespace and detail state cannot
            survive it. */}
        <Route
          path="/kubernetes"
          element={
            <RequireAuth>
              <KubernetesPage />
            </RequireAuth>
          }
        />
        {/* Cluster connection management. This static segment MUST stay before
            /kubernetes/:clusterId: react-router matches in declaration order, so
            the dynamic route would otherwise read "clusters" as a cluster id and
            send the operator to a browser view for a cluster that does not exist.
            The server refuses "clusters" as a cluster id for the same reason. */}
        <Route
          path="/kubernetes/clusters"
          element={
            <RequireAuth>
              <KubernetesClustersPage />
            </RequireAuth>
          }
        />
        <Route
          path="/kubernetes/:clusterId"
          element={
            <RequireAuth>
              <KubernetesPage />
            </RequireAuth>
          }
        />
        <Route
          path="/kubernetes/:clusterId/:kind"
          element={
            <RequireAuth>
              <KubernetesPage />
            </RequireAuth>
          }
        />
        <Route
          path="/kubernetes/:clusterId/:kind/:name"
          element={
            <RequireAuth>
              <KubernetesDetailPage />
            </RequireAuth>
          }
        />
        <Route
          path="/settings"
          element={
            <RequireAuth>
              <SettingsPage />
            </RequireAuth>
          }
        />
      </Route>
      <Route path="*" element={<Navigate to="/" replace />} />
    </Routes>
  )
}
