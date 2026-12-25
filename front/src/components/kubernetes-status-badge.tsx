import { Badge } from "@/components/ui/badge"
import { cn } from "@/lib/utils"
import { statusTone, type KubernetesTone } from "@/lib/kubernetes-ui"

// Each tone is a full class string rather than a token suffix so Tailwind's
// scanner sees the literal classes and keeps them in the build.
const toneStyles: Record<KubernetesTone, string> = {
  ok: "bg-emerald-500/10 text-emerald-700 border-emerald-600/30 dark:bg-emerald-500/15 dark:text-emerald-400 dark:border-emerald-500/30",
  warn: "bg-amber-500/10 text-amber-700 border-amber-600/30 dark:bg-amber-500/15 dark:text-amber-400 dark:border-amber-500/30",
  bad: "bg-red-500/10 text-red-700 border-red-600/30 dark:bg-red-500/15 dark:text-red-400 dark:border-red-500/30",
  muted:
    "bg-zinc-500/10 text-zinc-600 border-zinc-500/30 dark:bg-zinc-500/15 dark:text-zinc-400 dark:border-zinc-500/30",
}

const dotStyles: Record<KubernetesTone, string> = {
  ok: "bg-emerald-500 dark:bg-emerald-400",
  warn: "bg-amber-500 dark:bg-amber-400",
  bad: "bg-red-500 dark:bg-red-400",
  muted: "bg-zinc-500 dark:bg-zinc-400",
}

// KubernetesStatusBadge colours a server-derived status string. The tone is
// computed from the text, not passed in, so every caller classifies "3/3 ready"
// and "CrashLoopBackOff" the same way.
export function KubernetesStatusBadge({
  status,
  className,
}: {
  status: string
  className?: string
}) {
  const tone = statusTone(status)
  return (
    <Badge variant="outline" className={cn("gap-1.5", toneStyles[tone], className)}>
      <span className={cn("size-1.5 rounded-full", dotStyles[tone])} />
      {status || "—"}
    </Badge>
  )
}

// KubernetesToneBadge renders an explicit tone for values that are not a status
// string, such as an event type or a rollout verdict.
export function KubernetesToneBadge({
  tone,
  children,
  className,
}: {
  tone: KubernetesTone
  children: React.ReactNode
  className?: string
}) {
  return (
    <Badge variant="outline" className={cn("gap-1.5", toneStyles[tone], className)}>
      <span className={cn("size-1.5 rounded-full", dotStyles[tone])} />
      {children}
    </Badge>
  )
}
