import { useCallback, useEffect, useState } from "react"
import * as DialogPrimitive from "@radix-ui/react-dialog"
import { Activity, LogOut, Menu, X } from "lucide-react"
import { Link, useLocation } from "react-router-dom"

import { ConsoleNavList } from "@/components/console-sidebar"
import { Button } from "@/components/ui/button"
import { useAuth } from "@/lib/auth"
import { useSettings } from "@/lib/settings"

// Below lg the permanent rail is hidden, so this sheet is the only way to move
// between console pages on a phone or a narrow window. It renders the same
// ConsoleNavList as the desktop sidebar, which is what keeps the four groups,
// the ten entries and the active rules from drifting apart.
//
// It is built from the Radix dialog primitives instead of ui/dialog.tsx on
// purpose: the shared DialogContent is a centred modal used by the business
// forms, and reshaping it into a left sheet would change every one of them.
export function MobileNavDrawer() {
  const { user, logout } = useAuth()
  const settings = useSettings()
  const { pathname } = useLocation()
  const [open, setOpen] = useState(false)

  const close = useCallback(() => setOpen(false), [])

  // Every route change dismisses the sheet, whichever way it was triggered.
  // An entry can also point at the page already on screen; then the pathname
  // does not change and ConsoleNavList closes the sheet through onNavigate.
  useEffect(() => {
    setOpen(false)
  }, [pathname])

  // Widening past lg brings the permanent rail back, and a sheet left open on
  // top of it would trap focus on a viewport that already has navigation.
  useEffect(() => {
    const wide = window.matchMedia("(min-width: 1024px)")
    const onChange = () => {
      if (wide.matches) setOpen(false)
    }
    wide.addEventListener("change", onChange)
    return () => wide.removeEventListener("change", onChange)
  }, [])

  const handleLogout = useCallback(() => {
    setOpen(false)
    void logout()
  }, [logout])

  return (
    <DialogPrimitive.Root open={open} onOpenChange={setOpen}>
      <DialogPrimitive.Trigger asChild>
        <button
          type="button"
          aria-label="打开控制台导航"
          title="打开控制台导航"
          className="inline-flex size-9 shrink-0 items-center justify-center rounded-lg text-muted-foreground transition hover:bg-accent hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none lg:hidden"
        >
          <Menu className="size-4" aria-hidden="true" />
        </button>
      </DialogPrimitive.Trigger>
      <DialogPrimitive.Portal>
        <DialogPrimitive.Overlay
          data-slot="mobile-nav-overlay"
          className="fixed inset-0 z-50 bg-black/50 animate-drawer-overlay-in"
        />
        <DialogPrimitive.Content
          data-slot="mobile-nav-panel"
          className="fixed inset-y-0 left-0 z-50 flex w-72 max-w-[85vw] flex-col border-r bg-surface-elevated shadow-lg outline-none animate-drawer-in"
        >
          <div className="flex h-14 shrink-0 items-center gap-2 border-b px-4">
            <DialogPrimitive.Title className="flex min-w-0 flex-1 items-center gap-2 text-base font-semibold">
              <Activity
                className="size-5 shrink-0 text-brand"
                aria-hidden="true"
              />
              <span className="truncate whitespace-nowrap">
                {settings.site_name}
              </span>
            </DialogPrimitive.Title>
            <DialogPrimitive.Description className="sr-only">
              控制台导航菜单，包含监控、基础设施、安全与集成、系统四个分组
            </DialogPrimitive.Description>
            <DialogPrimitive.Close asChild>
              <button
                type="button"
                aria-label="关闭导航菜单"
                title="关闭导航菜单"
                className="inline-flex size-9 shrink-0 items-center justify-center rounded-lg text-muted-foreground transition hover:bg-accent hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
              >
                <X className="size-4" aria-hidden="true" />
              </button>
            </DialogPrimitive.Close>
          </div>
          {/* min-h-0 + overflow-y-auto is what keeps 系统 (审计 / 设置) reachable
              on a short 390px screen once the group titles take their space. */}
          <div className="min-h-0 flex-1 overflow-y-auto">
            <ConsoleNavList onNavigate={close} />
          </div>
          <div className="shrink-0 border-t px-3 py-3">
            {user ? (
              <>
                <div
                  className="truncate text-xs text-muted-foreground"
                  title={user.email}
                >
                  {user.email}
                </div>
                <Button
                  variant="outline"
                  size="sm"
                  onClick={handleLogout}
                  className="mt-2 w-full justify-start whitespace-nowrap"
                >
                  <LogOut className="size-4" aria-hidden="true" />
                  退出登录
                </Button>
              </>
            ) : (
              <Button
                asChild
                variant="outline"
                size="sm"
                className="w-full whitespace-nowrap"
              >
                <Link to="/login" onClick={close}>
                  登录
                </Link>
              </Button>
            )}
          </div>
        </DialogPrimitive.Content>
      </DialogPrimitive.Portal>
    </DialogPrimitive.Root>
  )
}
