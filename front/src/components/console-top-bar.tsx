import type { ReactNode } from "react"
import { LogOut } from "lucide-react"

import { SidebarCollapseButton } from "@/components/console-sidebar"
import { ThemeToggle } from "@/components/theme-toggle"
import { Button } from "@/components/ui/button"
import { useAuth } from "@/lib/auth"

interface ConsoleTopBarProps {
  collapsed: boolean
  onToggleCollapsed: () => void
  /** Module the operator is currently in, resolved from the pathname. */
  moduleName: string
  /**
   * Slot for the narrow-screen navigation trigger. The desktop collapse button
   * lives here; below lg the mobile drawer trigger mounts in the same place so
   * later work only has to pass it in, not restructure the bar.
   */
  menuTrigger?: ReactNode
}

// Console chrome: one 3.5rem row so it lines up with the sidebar brand header.
// Everything on the right is nowrap + shrink-0 and the module name owns the
// flexible space, which is what keeps a narrow viewport on a single line.
export function ConsoleTopBar({
  collapsed,
  onToggleCollapsed,
  moduleName,
  menuTrigger,
}: ConsoleTopBarProps) {
  const { user, logout } = useAuth()
  return (
    <header className="sticky top-0 z-40 h-14 border-b bg-surface-elevated/85 backdrop-blur">
      <div className="flex h-full items-center gap-2 px-3 sm:px-4">
        {menuTrigger}
        <div className="hidden lg:flex">
          <SidebarCollapseButton
            collapsed={collapsed}
            onToggleCollapsed={onToggleCollapsed}
          />
        </div>
        {/* Not a heading: every page already renders its own <h1>, so this is
            plain chrome text that names the module. */}
        <div
          className="min-w-0 flex-1 truncate text-sm font-semibold whitespace-nowrap sm:text-base"
          title={moduleName}
        >
          {moduleName}
        </div>
        <div className="flex shrink-0 items-center gap-2">
          <ThemeToggle />
          {user ? (
            <>
              <span className="hidden max-w-[16rem] truncate text-sm whitespace-nowrap text-muted-foreground md:inline">
                {user.email}
              </span>
              <Button
                variant="ghost"
                size="sm"
                onClick={() => void logout()}
                className="whitespace-nowrap"
              >
                <LogOut className="size-4" />
                退出
              </Button>
            </>
          ) : null}
        </div>
      </div>
    </header>
  )
}
