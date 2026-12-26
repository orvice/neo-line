import { Link, useLocation } from "react-router-dom"
import { Activity, PanelLeftClose, PanelLeftOpen } from "lucide-react"

import {
  consoleNavGroups,
  isNavItemActive,
  type ConsoleNavItem,
} from "@/components/console-nav"
import { useSettings } from "@/lib/settings"
import { cn } from "@/lib/utils"

interface ConsoleNavListProps {
  /** Icon-only rail: labels and group titles are hidden, icons keep a tooltip. */
  collapsed?: boolean
  /** Runs after an entry is clicked; the mobile drawer uses it to close itself. */
  onNavigate?: () => void
}

function navItemClass(collapsed: boolean, active: boolean): string {
  return cn(
    "flex items-center gap-2.5 rounded-lg px-3 py-2 text-sm font-medium whitespace-nowrap transition",
    collapsed && "justify-center px-0",
    active
      ? "bg-card text-foreground shadow-xs ring ring-hairline"
      : "text-muted-foreground hover:bg-accent hover:text-foreground"
  )
}

function ConsoleNavEntry({
  item,
  pathname,
  collapsed,
  onNavigate,
}: {
  item: ConsoleNavItem
  pathname: string
  collapsed: boolean
  onNavigate?: () => void
}) {
  const active = isNavItemActive(item, pathname)
  const Icon = item.icon
  return (
    <Link
      to={item.to}
      onClick={onNavigate}
      aria-current={active ? "page" : undefined}
      aria-label={collapsed ? item.label : undefined}
      title={collapsed ? item.label : undefined}
      className={navItemClass(collapsed, active)}
    >
      <Icon
        className={cn("size-4 shrink-0", active && "text-brand")}
        aria-hidden="true"
      />
      {collapsed ? null : <span className="truncate">{item.label}</span>}
    </Link>
  )
}

// One list, two presentations: the desktop sidebar and the mobile drawer both
// render this, so group order, entries and active rules cannot drift apart.
export function ConsoleNavList({
  collapsed = false,
  onNavigate,
}: ConsoleNavListProps) {
  const { pathname } = useLocation()
  return (
    <nav aria-label="控制台导航" className="flex flex-col gap-1 px-3 py-3">
      {consoleNavGroups.map((group, index) => (
        <div key={group.id} className="flex flex-col gap-1">
          {collapsed && index > 0 ? (
            <div className="my-2 h-px bg-hairline" aria-hidden="true" />
          ) : null}
          {collapsed ? (
            <span className="sr-only">{group.label}</span>
          ) : (
            <div
              className={cn(
                "px-3 pb-1 text-xs font-medium whitespace-nowrap text-muted-foreground",
                index === 0 ? "pt-0" : "pt-3"
              )}
            >
              {group.label}
            </div>
          )}
          {group.items.map((item) => (
            <ConsoleNavEntry
              key={item.to}
              item={item}
              pathname={pathname}
              collapsed={collapsed}
              onNavigate={onNavigate}
            />
          ))}
        </div>
      ))}
    </nav>
  )
}

// Desktop-only rail. It is hidden below lg because the mobile drawer owns that
// breakpoint, and the width transition keeps the collapse animation honest.
export function ConsoleSidebar({ collapsed }: { collapsed: boolean }) {
  const settings = useSettings()
  return (
    <aside
      className={cn(
        "sticky top-0 hidden h-[100dvh] shrink-0 flex-col border-r bg-surface-elevated transition-[width] duration-200 lg:flex",
        collapsed ? "w-16" : "w-60"
      )}
    >
      <div
        className={cn(
          "flex h-14 shrink-0 items-center border-b",
          collapsed ? "justify-center px-2" : "px-4"
        )}
      >
        <Link
          to="/dashboard"
          title={collapsed ? settings.site_name : undefined}
          className="flex min-w-0 items-center gap-2 font-semibold"
        >
          <Activity className="size-5 shrink-0 text-brand" aria-hidden="true" />
          <span
            className={cn(
              "truncate whitespace-nowrap",
              collapsed && "sr-only"
            )}
          >
            {settings.site_name}
          </span>
        </Link>
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto">
        <ConsoleNavList collapsed={collapsed} />
      </div>
    </aside>
  )
}

export function SidebarCollapseButton({
  collapsed,
  onToggleCollapsed,
}: {
  collapsed: boolean
  onToggleCollapsed: () => void
}) {
  const label = collapsed ? "展开侧边栏" : "折叠侧边栏"
  const Icon = collapsed ? PanelLeftOpen : PanelLeftClose
  return (
    <button
      type="button"
      onClick={onToggleCollapsed}
      title={label}
      aria-label={label}
      aria-expanded={!collapsed}
      className="inline-flex size-9 shrink-0 items-center justify-center rounded-lg text-muted-foreground transition hover:bg-accent hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring focus-visible:outline-none"
    >
      <Icon className="size-4" aria-hidden="true" />
    </button>
  )
}
