import {
  Activity,
  BellRing,
  Boxes,
  FileSearch,
  FolderTree,
  LayoutDashboard,
  Plug,
  Server,
  Settings as SettingsIcon,
  ShieldCheck,
  type LucideIcon,
} from "lucide-react"

// The console navigation lives in one data structure so the desktop sidebar and
// the mobile drawer (added in a later change) can never drift apart: both render
// the same groups and ask the same matching function what is active.
export interface ConsoleNavItem {
  /** Route the entry navigates to. */
  to: string
  /** Visible label, also the module name shown in the console top bar. */
  label: string
  icon: LucideIcon
  /**
   * Path prefix that keeps the entry highlighted, defaulting to `to`. The
   * certificates entry needs it: it links to /certificates/managed but every
   * /certificates/* page (issuers, dns-accounts, a certificate detail) belongs
   * to the same module.
   */
  matchPrefix?: string
  /** Highlight on an exact pathname match only (the public status page). */
  exact?: boolean
}

export interface ConsoleNavGroup {
  id: string
  label: string
  items: ConsoleNavItem[]
}

export const consoleNavGroups: ConsoleNavGroup[] = [
  {
    id: "monitoring",
    label: "监控",
    items: [
      { to: "/dashboard", label: "总览", icon: LayoutDashboard },
      { to: "/monitor-groups", label: "分组", icon: FolderTree },
      { to: "/notify-groups", label: "通知组", icon: BellRing },
      { to: "/", label: "公开状态", icon: Activity, exact: true },
    ],
  },
  {
    id: "infrastructure",
    label: "基础设施",
    items: [
      { to: "/servers", label: "服务器", icon: Server },
      { to: "/kubernetes", label: "集群", icon: Boxes },
    ],
  },
  {
    id: "security",
    label: "安全与集成",
    items: [
      {
        to: "/certificates/managed",
        label: "证书",
        icon: ShieldCheck,
        matchPrefix: "/certificates",
      },
      { to: "/mcp", label: "MCP", icon: Plug },
    ],
  },
  {
    id: "system",
    label: "系统",
    items: [
      { to: "/audit-logs", label: "审计", icon: FileSearch },
      { to: "/settings", label: "设置", icon: SettingsIcon },
    ],
  },
]

/** Module name used when a console path matches no navigation entry. */
export const CONSOLE_FALLBACK_MODULE = "控制台"

// A navigation entry owns its route and every nested route below it. Prefixes
// are compared on path segments, so /servers never lights up /server-notes.
export function isNavItemActive(
  item: ConsoleNavItem,
  pathname: string
): boolean {
  if (item.exact) return pathname === item.to
  const prefix = item.matchPrefix ?? item.to
  return pathname === prefix || pathname.startsWith(`${prefix}/`)
}

// resolveCurrentModule names the module the operator is looking at, so the
// console top bar always says where a page belongs even on a detail route.
export function resolveCurrentModule(pathname: string): string {
  for (const group of consoleNavGroups) {
    for (const item of group.items) {
      if (isNavItemActive(item, pathname)) return item.label
    }
  }
  return CONSOLE_FALLBACK_MODULE
}

// SIDEBAR_COLLAPSED_STORAGE_KEY keeps its pre-rename value so an operator's
// sidebar preference survives the rename. It is a browser-side preference, not
// user-visible naming.
export const SIDEBAR_COLLAPSED_STORAGE_KEY = "neo-line-sidebar-collapsed"

// Only the boolean collapsed flag is persisted; storage can be unavailable
// (private mode, blocked cookies) and that must never break the layout.
export function readSidebarCollapsed(): boolean {
  if (typeof localStorage === "undefined") return false
  try {
    return localStorage.getItem(SIDEBAR_COLLAPSED_STORAGE_KEY) === "true"
  } catch {
    return false
  }
}

export function writeSidebarCollapsed(collapsed: boolean): void {
  if (typeof localStorage === "undefined") return
  try {
    localStorage.setItem(
      SIDEBAR_COLLAPSED_STORAGE_KEY,
      collapsed ? "true" : "false"
    )
  } catch {
    // Keep the in-memory state; the preference simply will not survive a reload.
  }
}
