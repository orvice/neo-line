import { useCallback, useEffect, useState } from "react"
import { Link, Outlet, useLocation } from "react-router-dom"
import { Activity } from "lucide-react"

import { ConsoleSidebar } from "@/components/console-sidebar"
import { ConsoleTopBar } from "@/components/console-top-bar"
import { MobileNavDrawer } from "@/components/mobile-nav-drawer"
import { ThemeToggle } from "@/components/theme-toggle"
import { Button } from "@/components/ui/button"
import { useAuth } from "@/lib/auth"
import { useSettings } from "@/lib/settings"
import {
  readSidebarCollapsed,
  resolveCurrentModule,
  writeSidebarCollapsed,
} from "@/components/console-nav"

// The public status page keeps the old single-row header: brand, theme toggle
// and the sign-in / console actions. Every element is nowrap + shrink-0 and the
// site name absorbs the remaining space, so a long name truncates instead of
// pushing the buttons into a second line.
function StatusHeader() {
  const { user, logout } = useAuth()
  const location = useLocation()
  const settings = useSettings()
  return (
    <header className="sticky top-0 z-40 h-14 border-b bg-surface-elevated/85 backdrop-blur">
      <div className="mx-auto flex h-full max-w-[1200px] items-center justify-between gap-3 px-4 sm:px-6 lg:px-8">
        <Link
          to="/"
          className="flex min-w-0 items-center gap-2 font-semibold whitespace-nowrap"
        >
          <Activity className="size-5 shrink-0 text-brand" aria-hidden="true" />
          <span className="truncate">{settings.site_name}</span>
        </Link>
        <div className="flex shrink-0 items-center gap-2">
          <ThemeToggle />
          {user ? (
            <>
              <Button asChild variant="outline" size="sm" className="whitespace-nowrap">
                <Link to="/dashboard">进入控制台</Link>
              </Button>
              <Button
                variant="ghost"
                size="sm"
                onClick={() => void logout()}
                className="whitespace-nowrap"
              >
                退出
              </Button>
            </>
          ) : (
            <Button asChild variant="outline" size="sm" className="whitespace-nowrap">
              <Link to="/login" state={{ from: location.pathname }}>
                登录
              </Link>
            </Button>
          )}
        </div>
      </div>
    </header>
  )
}

export function Layout() {
  const location = useLocation()
  const settings = useSettings()
  const [collapsed, setCollapsed] = useState(readSidebarCollapsed)
  const isStatusPage = location.pathname === "/"

  useEffect(() => {
    document.title = settings.site_name
  }, [settings.site_name])

  const toggleCollapsed = useCallback(() => {
    setCollapsed((previous) => {
      const next = !previous
      writeSidebarCollapsed(next)
      return next
    })
  }, [])

  if (isStatusPage) {
    return (
      <div className="flex min-h-[100dvh] flex-col bg-background">
        <StatusHeader />
        <main className="flex-1">
          <Outlet />
        </main>
      </div>
    )
  }

  return (
    <div className="flex min-h-[100dvh] bg-background">
      <ConsoleSidebar collapsed={collapsed} />
      {/* min-w-0 lets a wide Kubernetes table or a Pod log scroll inside the
          column instead of stretching the viewport. */}
      <div className="flex min-w-0 flex-1 flex-col">
        <ConsoleTopBar
          collapsed={collapsed}
          onToggleCollapsed={toggleCollapsed}
          moduleName={resolveCurrentModule(location.pathname)}
          menuTrigger={<MobileNavDrawer />}
        />
        <main className="mx-auto w-full max-w-7xl flex-1 px-4 py-6 sm:px-6">
          <Outlet />
        </main>
      </div>
    </div>
  )
}
