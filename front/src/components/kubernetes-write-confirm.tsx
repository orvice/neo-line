import { AlertTriangle, ArrowRight, GitCompare } from "lucide-react"

import type { KubernetesFieldChange } from "@/lib/types"
import {
  diffRouteLines,
  renderIngressRoute,
  type RouteDiffLine,
} from "@/lib/kubernetes-write"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"

// KubernetesWriteConfirmDialog is the gate every mutation passes through.
//
// It shows the exact target (cluster id and name, namespace, resource) and the
// complete field diff before anything is submitted. The point is that an operator
// can answer "what will this change, and where" from the dialog alone: a
// confirmation that only says "are you sure" moves the risk to the operator's
// memory, and memory is what fails at 3am.
export function KubernetesWriteConfirmDialog({
  open,
  onOpenChange,
  title,
  target,
  changes,
  routeDiff,
  warnings,
  errors,
  pending,
  confirmText = "确认提交",
  onConfirm,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  title: string
  // target is pre-formatted so the dialog cannot forget to name the cluster.
  target: string
  changes: KubernetesFieldChange[]
  // routeDiff is the Ingress route comparison, which needs a line-level view
  // rather than a single before/after string.
  routeDiff?: { before: string; after: string } | null
  warnings?: string[]
  // errors blocks submission: the draft is invalid, so there is nothing safe to
  // send.
  errors?: string[]
  pending?: boolean
  confirmText?: string
  onConfirm: () => void
}) {
  const blocked = (errors?.length ?? 0) > 0

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>
            变更将直接提交 Kubernetes API，用于临时验证；GitOps 托管的资源按既有流程处理。
          </DialogDescription>
        </DialogHeader>

        <div className="flex flex-col gap-4">
          <div className="flex flex-col gap-1">
            <span className="text-muted-foreground text-xs">目标</span>
            <span className="font-mono text-sm break-all">{target}</span>
          </div>

          {errors && errors.length > 0 ? (
            <div className="flex flex-col gap-1.5 rounded-md bg-destructive/10 px-3 py-2 text-sm">
              <span className="text-destructive flex items-center gap-1.5 font-medium">
                <AlertTriangle className="size-4" />
                无法提交：请先修正以下问题
              </span>
              <ul className="text-destructive ml-4 list-disc text-xs">
                {errors.map((error) => (
                  <li key={error}>{error}</li>
                ))}
              </ul>
            </div>
          ) : null}

          {changes.length > 0 ? (
            <div className="flex flex-col gap-2">
              <span className="text-muted-foreground flex items-center gap-1.5 text-xs">
                <GitCompare className="size-3.5" />
                字段差异（before → after）
              </span>
              <div className="flex flex-col divide-y rounded-md border">
                {changes.map((change) => (
                  <FieldChangeRow key={change.field} change={change} />
                ))}
              </div>
            </div>
          ) : null}

          {routeDiff ? (
            <div className="flex flex-col gap-2">
              <span className="text-muted-foreground flex items-center gap-1.5 text-xs">
                <GitCompare className="size-3.5" />
                路由与 TLS 差异（服务端整体替换 rules 与 tls）
              </span>
              <RouteDiff before={routeDiff.before} after={routeDiff.after} />
            </div>
          ) : null}

          {warnings && warnings.length > 0 ? (
            <div className="flex flex-col gap-1.5 rounded-md bg-amber-500/10 px-3 py-2 text-sm text-amber-700 dark:text-amber-400">
              <span className="flex items-center gap-1.5 font-medium">
                <AlertTriangle className="size-4" />
                风险提示
              </span>
              <ul className="ml-4 list-disc text-xs">
                {warnings.map((warning) => (
                  <li key={warning}>{warning}</li>
                ))}
              </ul>
            </div>
          ) : null}
        </div>

        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)}>
            取消
          </Button>
          <Button
            disabled={pending || blocked}
            onClick={onConfirm}
            title={blocked ? "存在未修正的问题" : undefined}
          >
            {pending ? "提交中…" : confirmText}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// FieldChangeRow shows one field's before and after side by side. A missing value
// renders as an em dash rather than a blank, so "was empty" and "row is broken"
// look different.
function FieldChangeRow({ change }: { change: KubernetesFieldChange }) {
  return (
    <div className="flex flex-col gap-1.5 px-3 py-2.5">
      <code className="text-xs font-medium break-all">{change.field}</code>
      <div className="flex flex-col gap-1.5 sm:flex-row sm:items-start sm:gap-3">
        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
          <span className="text-muted-foreground text-xs">before</span>
          <span className="bg-destructive/10 rounded px-2 py-1 font-mono text-xs break-all whitespace-pre-wrap">
            {change.before === "" ? "—" : change.before}
          </span>
        </div>
        <ArrowRight className="text-muted-foreground mt-4 hidden size-4 shrink-0 sm:block" />
        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
          <span className="text-muted-foreground text-xs">after</span>
          <span className="rounded bg-emerald-500/10 px-2 py-1 font-mono text-xs break-all whitespace-pre-wrap">
            {change.after === "" ? "—" : change.after}
          </span>
        </div>
      </div>
    </div>
  )
}

// RouteDiff renders the route comparison line by line. A removed line is struck
// through and red; an added line is green. This is what makes a wholesale
// replacement honest: if the operator drops a rule from the editor, the dialog
// shows that rule disappearing rather than showing two blocks to eyeball.
function RouteDiff({ before, after }: { before: string; after: string }) {
  const rows = diffRouteLines(before, after)
  if (rows.length === 0) {
    return <p className="text-muted-foreground text-sm">路由与 TLS 均无变化</p>
  }
  return (
    <div className="flex flex-col gap-1 rounded-md border p-2">
      <div className="flex flex-wrap items-center gap-1.5">
        <Badge variant="outline" className="bg-destructive/10">
          − 移除
        </Badge>
        <Badge variant="outline" className="bg-emerald-500/10">
          + 新增
        </Badge>
        <Badge variant="outline">未变</Badge>
      </div>
      <div className="flex flex-col gap-0.5 font-mono text-xs">
        {rows.map((row, index) => (
          <RouteDiffRow key={`${row.kind}-${index}-${row.text}`} row={row} />
        ))}
      </div>
    </div>
  )
}

function RouteDiffRow({ row }: { row: RouteDiffLine }) {
  const prefix = row.kind === "removed" ? "−" : row.kind === "added" ? "+" : " "
  const className =
    row.kind === "removed"
      ? "bg-destructive/10 text-destructive line-through"
      : row.kind === "added"
        ? "bg-emerald-500/10 text-emerald-700 dark:text-emerald-400"
        : "text-muted-foreground"
  return (
    <span className={`rounded px-1.5 py-0.5 break-all whitespace-pre-wrap ${className}`}>
      {prefix} {row.text}
    </span>
  )
}

// renderRouteForDialog is re-exported through the write helpers; this keeps the
// dialog's import list short while making the dependency explicit.
export { renderIngressRoute }
