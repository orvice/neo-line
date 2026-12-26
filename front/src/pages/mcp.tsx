import { useMemo, useState } from "react"
import { Link } from "react-router-dom"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import {
  Check,
  Copy,
  KeyRound,
  Plug,
  Plus,
  RefreshCw,
  ShieldCheck,
  Trash2,
} from "lucide-react"
import { toast } from "sonner"

import { api, ApiError } from "@/lib/api"
import type { KubernetesPermissionValue, McpToken } from "@/lib/types"
import { formatRelative, formatTime } from "@/lib/format"
import { ConfirmDialog } from "@/components/confirm-dialog"
import {
  KubernetesTokenAccessBadges,
  KubernetesTokenAccessEditor,
} from "@/components/kubernetes-token-access"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"

type ToolEntry = {
  name: string
  description: string
}

const readTools: ToolEntry[] = [
  { name: "get_status_overview", description: "读取公开状态页使用的分组、server、monitor 与 uptime 概览。" },
  { name: "list_servers", description: "列出 server，支持按 environment、tags 过滤。" },
  { name: "get_server", description: "按 id 查询单个 server。" },
  { name: "get_server_health", description: "查询 server 聚合健康状态及各状态 monitor 数量。" },
  { name: "list_server_events", description: "查询 server 健康状态变更事件。" },
  { name: "list_monitors", description: "列出指定 server 下的 monitor。" },
  { name: "get_monitor", description: "按 server_id + monitor_id 查询单个 monitor。" },
  { name: "list_check_results", description: "查询 monitor 探测结果，支持 RFC3339 时间范围。" },
  { name: "get_monitor_uptime", description: "查询 monitor 的 Kuma 风格滚动可用率窗口。" },
  { name: "list_monitor_groups", description: "列出所有 monitor 分组及其 alert policy。" },
  { name: "get_monitor_group", description: "按 group_id 查询单个分组。" },
  { name: "list_monitors_by_group", description: "列出指定分组下的 monitor（跨 server）。" },
  { name: "list_notify_groups", description: "列出通知组及其 webhook / chat channel 配置。" },
  { name: "get_notify_group", description: "按 notify_group_id 查询单个通知组。" },
]

const writeTools: ToolEntry[] = [
  { name: "create_server", description: "创建一个被监控的 server。" },
  { name: "update_server", description: "按 id 更新 server。" },
  { name: "delete_server", description: "按 id 删除 server，同时删除其下所有 monitor。" },
  { name: "create_monitor", description: "在指定 server 下创建 monitor。" },
  { name: "update_monitor", description: "按 server_id + monitor_id 更新 monitor。" },
  { name: "delete_monitor", description: "按 server_id + monitor_id 删除 monitor。" },
  { name: "create_monitor_group", description: "创建 monitor 分组及其 alert policy。" },
  { name: "update_monitor_group", description: "按 group_id 更新分组与 alert policy。" },
  { name: "delete_monitor_group", description: "按 group_id 删除分组。" },
  { name: "create_notify_group", description: "创建通知组及其派发通道。" },
  { name: "update_notify_group", description: "按 notify_group_id 更新通知组。" },
  { name: "delete_notify_group", description: "按 notify_group_id 删除通知组。" },
]

const sshTools: ToolEntry[] = [
  { name: "ssh_test_connection", description: "对指定 server 建立 SSH 连接并执行轻量探测命令。" },
  { name: "ssh_exec", description: "在启用 SSH 的 server 上执行命令，返回 stdout、stderr 与 exit code。" },
]

// The Kubernetes tools, split by the permission each requires.
//
// Every one of them names cluster_id explicitly, and the namespaced kinds also
// require namespace: there is no ambient "current cluster", so a call cannot land
// on a cluster the caller did not name. The write tools complete validate →
// submit → read back → audit in a single call.
const k8sReadTools: ToolEntry[] = [
  {
    name: "k8s_list_clusters",
    description:
      "列出该 Token 可访问的集群（脱敏：仅 id、展示名与 server_host）。需显式授予 k8s_permission 与 allowed_clusters。",
  },
  {
    name: "k8s_list_resources",
    description:
      "在指定 cluster_id 列出 10 类受支持资源之一；命名空间级资源必须传 namespace，集群级（Namespace / Node）必须留空。",
  },
  {
    name: "k8s_get_resource",
    description:
      "按 cluster_id + kind + namespace + name 读取单个资源详情（含容器、副本、路由等专属块与关联 Pod）。",
  },
  {
    name: "k8s_list_events",
    description:
      "读取某资源的关联 Events，按 involved object 匹配；可传 uid 排除同名重建对象的事件。",
  },
  {
    name: "k8s_get_pod_logs",
    description:
      "读取指定容器当前或上一次运行日志；tail_lines 默认 200 / 上限 2000，内容上限 1 MiB 并返回 truncated 标记。",
  },
]

const k8sWriteTools: ToolEntry[] = [
  {
    name: "k8s_update_workload_image",
    description:
      "修改 Deployment / StatefulSet / DaemonSet 指定容器的镜像。必须传 resource_version；单次调用完成校验、提交、回读与审计。",
  },
  {
    name: "k8s_scale_workload",
    description:
      "调整 Deployment / StatefulSet 副本数（0–1000）。DaemonSet 会被明确拒绝，因为其副本数由节点数决定。",
  },
  {
    name: "k8s_restart_workload",
    description:
      "对 Deployment / StatefulSet / DaemonSet 滚动重启（写 restartedAt 注解，与 kubectl rollout restart 同机制）。",
  },
  {
    name: "k8s_update_ingress",
    description:
      "整体替换现有 Ingress 的 rules 与 tls 引用；保留 ingressClassName、注解与默认后端，不读取 Secret 内容。",
  },
]

function CodeBlock({ code, language = "" }: { code: string; language?: string }) {
  const [copied, setCopied] = useState(false)

  const onCopy = async () => {
    try {
      await navigator.clipboard.writeText(code)
      setCopied(true)
      window.setTimeout(() => setCopied(false), 1500)
    } catch {
      toast.error("复制失败，请手动选择文本")
    }
  }

  return (
    <div className="group relative">
      <pre className="bg-muted/60 text-foreground overflow-x-auto rounded-md border p-3 text-xs leading-relaxed">
        <code data-language={language}>{code}</code>
      </pre>
      <Button
        type="button"
        variant="ghost"
        size="icon"
        onClick={onCopy}
        className="absolute right-1.5 top-1.5 size-7 opacity-0 transition group-hover:opacity-100 focus-visible:opacity-100"
        aria-label="复制代码"
      >
        {copied ? <Check className="size-3.5" /> : <Copy className="size-3.5" />}
      </Button>
    </div>
  )
}

export function McpPage() {
  const endpoint = useMemo(() => {
    if (typeof window === "undefined") return "/api/mcp"
    return `${window.location.origin}/api/mcp`
  }, [])

  const claudeConfig = `{
  "mcpServers": {
    "neo-line": {
      "type": "http",
      "url": "${endpoint}",
      "headers": {
        "Authorization": "Bearer <MCP_AUTH_TOKEN>"
      }
    }
  }
}`

  const curlExample = `curl -sN ${endpoint} \\
  -H 'Authorization: Bearer <MCP_AUTH_TOKEN>' \\
  -H 'Content-Type: application/json' \\
  -H 'Accept: application/json, text/event-stream' \\
  -d '{
    "jsonrpc": "2.0",
    "id": 1,
    "method": "tools/list"
  }'`

  return (
    <div className="animate-enter flex flex-col gap-6">
      <div>
        <div className="flex items-center gap-2">
          <Plug className="text-emerald-600 size-5 dark:text-emerald-400" />
          <h1 className="text-2xl font-semibold">MCP 接入</h1>
          <Badge variant="secondary">Streamable HTTP</Badge>
        </div>
        <p className="text-muted-foreground mt-1 text-sm">
          neo-line 内置 Model Context Protocol server，允许 AI 客户端以工具调用方式读写
          状态概览、server、monitor、monitor group、notify group，并可在启用 SSH 时执行远程命令。
        </p>
      </div>

      <Card>
        <CardHeader>
          <CardTitle>端点与鉴权</CardTitle>
          <CardDescription>
            端点挂载在 <code className="bg-muted rounded px-1">/api/mcp</code>，
            使用 streamable HTTP transport。生产环境务必配置鉴权 token。
          </CardDescription>
        </CardHeader>
        <CardContent className="flex flex-col gap-4">
          <div className="flex flex-col gap-1">
            <span className="text-muted-foreground text-xs uppercase tracking-wide">
              Endpoint URL
            </span>
            <CodeBlock code={endpoint} />
          </div>
          <div className="flex flex-col gap-2 text-sm">
            <p>
              请求需在 <code className="bg-muted rounded px-1">Authorization: Bearer &lt;token&gt;</code>{" "}
              或 <code className="bg-muted rounded px-1">X-MCP-Token: &lt;token&gt;</code>{" "}
              头中携带 token，否则返回 <code className="bg-muted rounded px-1">401</code>。
            </p>
            <ul className="text-muted-foreground ml-4 list-disc space-y-1 text-sm">
              <li>
                推荐在下方「访问 Token」中生成并管理多个 token，持久化存储于 MongoDB，可随时吊销。
              </li>
              <li>
                仍兼容环境变量{" "}
                <code className="bg-muted rounded px-1">MCP_AUTH_TOKEN</code>{" "}
                配置的静态 token。
              </li>
              <li>
                当未配置任何 token（环境变量为空且数据库无 token）时，
                <code className="bg-muted rounded px-1">/api/mcp</code>{" "}
                不做鉴权（仅适合受信任内网或本地开发）。
              </li>
              <li>
                Token 的 Kubernetes 权限与集群范围在下方「访问 Token」中按 Token 单独配置
                （<code className="bg-muted rounded px-1">k8s_permission</code> 与{" "}
                <code className="bg-muted rounded px-1">allowed_clusters</code>）；
                其余工具仍共用同一组 token。
              </li>
            </ul>
          </div>
        </CardContent>
      </Card>

      <TokenManager />

      <Card>
        <CardHeader>
          <CardTitle>客户端接入</CardTitle>
          <CardDescription>
            将下列配置粘贴到 MCP 客户端中，把 <code className="bg-muted rounded px-1">&lt;MCP_AUTH_TOKEN&gt;</code>{" "}
            替换为实际 token。
          </CardDescription>
        </CardHeader>
        <CardContent>
          <Tabs defaultValue="claude" className="flex flex-col gap-3">
            <TabsList>
              <TabsTrigger value="claude">Claude Desktop / Code</TabsTrigger>
              <TabsTrigger value="curl">curl</TabsTrigger>
            </TabsList>
            <TabsContent value="claude">
              <CodeBlock code={claudeConfig} language="json" />
              <p className="text-muted-foreground mt-2 text-xs">
                Claude Desktop 配置文件位于{" "}
                <code className="bg-muted rounded px-1">
                  ~/Library/Application Support/Claude/claude_desktop_config.json
                </code>{" "}
                （macOS）。Claude Code CLI 使用{" "}
                <code className="bg-muted rounded px-1">~/.claude.json</code>。
              </p>
            </TabsContent>
            <TabsContent value="curl">
              <CodeBlock code={curlExample} language="bash" />
              <p className="text-muted-foreground mt-2 text-xs">
                使用 JSON-RPC 直接调用 <code className="bg-muted rounded px-1">tools/list</code>{" "}
                可以验证连接是否正常。
              </p>
            </TabsContent>
          </Tabs>
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>工具列表</CardTitle>
          <CardDescription>
            工具的输入 / 输出 schema 由 Go struct 通过 <code className="bg-muted rounded px-1">jsonschema</code>{" "}
            tag 自动推导，与 Connect API 行为一致。
          </CardDescription>
        </CardHeader>
        <CardContent>
          <Tabs defaultValue="read" className="flex flex-col gap-3">
            <TabsList>
              <TabsTrigger value="read">
                只读 <Badge variant="secondary" className="ml-1.5">{readTools.length}</Badge>
              </TabsTrigger>
              <TabsTrigger value="write">
                写入 <Badge variant="secondary" className="ml-1.5">{writeTools.length}</Badge>
              </TabsTrigger>
              <TabsTrigger value="ssh">
                SSH <Badge variant="secondary" className="ml-1.5">{sshTools.length}</Badge>
              </TabsTrigger>
              <TabsTrigger value="k8s-read">
                K8s 只读{" "}
                <Badge variant="secondary" className="ml-1.5">
                  {k8sReadTools.length}
                </Badge>
              </TabsTrigger>
              <TabsTrigger value="k8s-write">
                K8s 写入{" "}
                <Badge variant="secondary" className="ml-1.5">
                  {k8sWriteTools.length}
                </Badge>
              </TabsTrigger>
            </TabsList>
            <TabsContent value="read">
              <ToolList tools={readTools} />
            </TabsContent>
            <TabsContent value="write">
              <ToolList tools={writeTools} />
              <p className="text-muted-foreground mt-3 text-xs">
                写入工具直接调用底层 store 方法，会执行 group ID 校验、默认字段填充等服务端逻辑。删除
                server 会级联删除其下 monitor。
              </p>
            </TabsContent>
            <TabsContent value="ssh">
              <ToolList tools={sshTools} />
              <p className="text-muted-foreground mt-3 text-xs">
                SSH 工具仅在服务端配置了 <code className="bg-muted rounded px-1">ssh.key_path</code>{" "}
                时注册；命令执行与连接测试会写入审计日志。
              </p>
            </TabsContent>
            <TabsContent value="k8s-read">
              <ToolList tools={k8sReadTools} />
              <p className="text-muted-foreground mt-3 text-xs">
                只读工具要求 Token 的 <code className="bg-muted rounded px-1">k8s_permission</code>{" "}
                至少为 <code className="bg-muted rounded px-1">read</code>。所有调用都显式传{" "}
                <code className="bg-muted rounded px-1">cluster_id</code>；命名空间级资源还必须传{" "}
                <code className="bg-muted rounded px-1">namespace</code>，集群级资源必须留空（服务端会拒绝带 namespace 的集群级请求）。
                这些工具在服务端启用 Kubernetes 能力后<strong>始终注册</strong>；尚无任何集群时{" "}
                <code className="bg-muted rounded px-1">k8s_list_clusters</code> 返回空列表，
                其余工具 fail-closed。集群由管理员在{" "}
                <Link to="/kubernetes/clusters" className="text-primary underline-offset-2 hover:underline">
                  Kubernetes → 管理集群
                </Link>{" "}
                中添加，添加后即时可用，无需重启。
              </p>
            </TabsContent>
            <TabsContent value="k8s-write">
              <ToolList tools={k8sWriteTools} />
              <p className="text-muted-foreground mt-3 text-xs">
                写工具要求 <code className="bg-muted rounded px-1">k8s_permission = write</code> 且目标集群在{" "}
                <code className="bg-muted rounded px-1">allowed_clusters</code> 内。全部写操作<strong>必填</strong>{" "}
                <code className="bg-muted rounded px-1">resource_version</code>：版本过期时返回{" "}
                <code className="bg-muted rounded px-1">Aborted</code>（并发冲突）并附当前版本，<strong>不会</strong>静默覆盖或自动重试。
                单次调用即完成校验、提交、回读与审计；响应区分「API 已受理」与「回读到的当前状态」，
                <code className="bg-muted rounded px-1">traffic_verified</code> 恒为 false，流量需操作者自行验证。
              </p>
            </TabsContent>
          </Tabs>
        </CardContent>
      </Card>
    </div>
  )
}

function TokenManager() {
  const queryClient = useQueryClient()
  const [createOpen, setCreateOpen] = useState(false)
  const [name, setName] = useState("")
  const [newSecret, setNewSecret] = useState<string | null>(null)
  const [deleting, setDeleting] = useState<McpToken | undefined>()
  const [editingAccess, setEditingAccess] = useState<McpToken | undefined>()

  // The creation form's Kubernetes grant. It starts at "none" — the fail-closed
  // default — so creating a token without touching these fields cannot grant
  // cluster access by accident.
  const [createPermission, setCreatePermission] =
    useState<KubernetesPermissionValue>("none")
  const [createClusters, setCreateClusters] = useState<string[]>([])

  const { data, isLoading, isError, error } = useQuery({
    queryKey: ["mcp-tokens"],
    queryFn: () => api.listMcpTokens(),
  })
  const tokens = data?.tokens ?? []

  const createMutation = useMutation({
    mutationFn: (input: { name: string; permission: KubernetesPermissionValue; clusters: string[] }) =>
      api.createMcpToken(input.name, {
        permission: input.permission,
        clusters: input.clusters,
      }),
    onSuccess: (res) => {
      queryClient.invalidateQueries({ queryKey: ["mcp-tokens"] })
      setNewSecret(res.secret)
      setCreateOpen(false)
      setName("")
      setCreatePermission("none")
      setCreateClusters([])
    },
    onError: (err) => {
      toast.error(err instanceof ApiError ? err.message : "创建失败")
    },
  })

  const deleteMutation = useMutation({
    mutationFn: (id: string) => api.deleteMcpToken(id),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["mcp-tokens"] })
      toast.success("Token 已吊销")
      setDeleting(undefined)
    },
    onError: (err) => {
      toast.error(err instanceof ApiError ? err.message : "吊销失败")
    },
  })

  return (
    <Card>
      <CardHeader>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <CardTitle>访问 Token</CardTitle>
            <CardDescription>
              生成多个 token 并持久化存储于 MongoDB。Token 明文仅在创建时显示一次，请妥善保存。
            </CardDescription>
          </div>
          <Button
            size="sm"
            onClick={() => {
              setName("")
              setCreateOpen(true)
            }}
          >
            <Plus />
            生成 Token
          </Button>
        </div>
      </CardHeader>
      <CardContent className="px-0">
        {isLoading ? (
          <div className="text-muted-foreground p-6 text-center text-sm">
            <RefreshCw className="mx-auto size-4 animate-spin" />
          </div>
        ) : isError ? (
          <div className="text-destructive p-6 text-center text-sm">
            {error instanceof ApiError ? error.message : "加载失败"}
          </div>
        ) : tokens.length === 0 ? (
          <div className="text-muted-foreground flex flex-col items-center gap-2 p-8 text-center">
            <KeyRound className="size-8 opacity-50" />
            暂无 token，点击右上角生成。
          </div>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>名称</TableHead>
                <TableHead>前缀</TableHead>
                <TableHead>Kubernetes 权限</TableHead>
                <TableHead>创建时间</TableHead>
                <TableHead>最近使用</TableHead>
                <TableHead className="text-right">操作</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {tokens.map((t) => (
                <TableRow key={t.id}>
                  <TableCell className="font-medium">{t.name}</TableCell>
                  <TableCell>
                    <code className="bg-muted rounded px-1.5 py-0.5 text-xs">
                      {t.prefix}…
                    </code>
                  </TableCell>
                  <TableCell>
                    <KubernetesTokenAccessBadges
                      permission={t.k8s_permission}
                      clusters={t.allowed_clusters}
                    />
                  </TableCell>
                  <TableCell className="text-muted-foreground text-sm">
                    {formatTime(t.created_at)}
                  </TableCell>
                  <TableCell className="text-muted-foreground text-sm">
                    {formatRelative(t.last_used_at)}
                  </TableCell>
                  <TableCell className="text-right">
                    <div className="flex items-center justify-end gap-1">
                      <Button
                        variant="ghost"
                        size="icon"
                        onClick={() => setEditingAccess(t)}
                        title="配置 Kubernetes 权限与集群范围"
                      >
                        <ShieldCheck />
                      </Button>
                      <Button
                        variant="ghost"
                        size="icon"
                        onClick={() => setDeleting(t)}
                        title="吊销"
                      >
                        <Trash2 className="text-destructive" />
                      </Button>
                    </div>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </CardContent>

      <Dialog open={createOpen} onOpenChange={setCreateOpen}>
        <DialogContent className="sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>生成 Token</DialogTitle>
            <DialogDescription>
              为该 token 起一个便于识别的名称，例如使用方或用途。Kubernetes 权限默认无，需要时再显式授予。
            </DialogDescription>
          </DialogHeader>
          <form
            id="create-mcp-token"
            className="flex flex-col gap-4"
            onSubmit={(e) => {
              e.preventDefault()
              const trimmed = name.trim()
              if (!trimmed) {
                toast.error("请输入名称")
                return
              }
              if (createPermission !== "none" && createClusters.length === 0) {
                toast.error("授予 Kubernetes 权限时必须至少选择一个集群")
                return
              }
              createMutation.mutate({
                name: trimmed,
                permission: createPermission,
                clusters: createClusters,
              })
            }}
          >
            <div className="flex flex-col gap-2">
              <Label htmlFor="mcp-token-name">名称</Label>
              <Input
                id="mcp-token-name"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="例如：claude-desktop"
                autoFocus
              />
            </div>
            <KubernetesTokenAccessEditor
              permission={createPermission}
              clusters={createClusters}
              onPermissionChange={(next) => {
                setCreatePermission(next)
                // Dropping to "none" clears the list rather than leaving an
                // authorization the permission no longer supports.
                if (next === "none") setCreateClusters([])
              }}
              onClustersChange={setCreateClusters}
              disabled={createMutation.isPending}
            />
          </form>
          <DialogFooter>
            <Button variant="outline" onClick={() => setCreateOpen(false)}>
              取消
            </Button>
            <Button
              type="submit"
              form="create-mcp-token"
              disabled={createMutation.isPending}
            >
              {createMutation.isPending ? "生成中…" : "生成"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog
        open={Boolean(newSecret)}
        onOpenChange={(o) => !o && setNewSecret(null)}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Token 已生成</DialogTitle>
            <DialogDescription>
              这是该 token 的明文，仅显示这一次。请立即复制并妥善保存，关闭后将无法再次查看。
            </DialogDescription>
          </DialogHeader>
          {newSecret && <CodeBlock code={newSecret} />}
          <DialogFooter>
            <Button onClick={() => setNewSecret(null)}>我已保存</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={Boolean(deleting)}
        onOpenChange={(o) => !o && setDeleting(undefined)}
        title="吊销 Token"
        description={`确定要吊销「${deleting?.name}」吗？使用该 token 的客户端将立即失去访问权限。`}
        confirmText="吊销"
        pending={deleteMutation.isPending}
        onConfirm={() => deleting && deleteMutation.mutate(deleting.id)}
      />

      <KubernetesAccessDialog
        token={editingAccess}
        onClose={() => setEditingAccess(undefined)}
        onSaved={() => {
          queryClient.invalidateQueries({ queryKey: ["mcp-tokens"] })
          setEditingAccess(undefined)
        }}
      />
    </Card>
  )
}

// KubernetesAccessDialog edits an existing token's Kubernetes grant.
//
// It sends permission and cluster list in one call because the server replaces
// them together. Granting a permission without a cluster is refused here as well as
// server-side: an empty allowlist is not a wildcard, and letting the form submit it
// would produce a token that silently reaches nothing.
function KubernetesAccessDialog({
  token,
  onClose,
  onSaved,
}: {
  token: McpToken | undefined
  onClose: () => void
  onSaved: () => void
}) {
  const [permission, setPermission] = useState<KubernetesPermissionValue>("none")
  const [clusters, setClusters] = useState<string[]>([])

  // The form is seeded from the token being edited. Seeding is keyed on the token
  // id so opening a different token starts from that token's grant rather than the
  // previous one's.
  const [seededTokenId, setSeededTokenId] = useState<string | undefined>(undefined)
  if (token && seededTokenId !== token.id) {
    setSeededTokenId(token.id)
    setPermission(token.k8s_permission)
    setClusters(token.allowed_clusters)
  }
  if (!token && seededTokenId !== undefined) {
    setSeededTokenId(undefined)
  }

  const mutation = useMutation({
    mutationFn: () =>
      api.updateMcpTokenK8sAccess(token!.id, { permission, clusters }),
    onSuccess: () => {
      toast.success("Kubernetes 权限已更新")
      onSaved()
    },
    onError: (err) => {
      toast.error(err instanceof ApiError ? err.message : "更新失败")
    },
  })

  return (
    <Dialog open={Boolean(token)} onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>配置 Kubernetes 权限</DialogTitle>
          <DialogDescription>
            为「{token?.name}」配置 MCP Kubernetes 工具的权限与集群范围。历史 Token
            默认无权限；改为无权限会同时清空集群列表。
          </DialogDescription>
        </DialogHeader>
        <div className="flex flex-col gap-4">
          <KubernetesTokenAccessEditor
            permission={permission}
            clusters={clusters}
            onPermissionChange={(next) => {
              setPermission(next)
              if (next === "none") setClusters([])
            }}
            onClustersChange={setClusters}
            disabled={mutation.isPending}
          />
          {permission !== "none" && clusters.length === 0 ? (
            <p className="text-destructive text-xs">
              授予权限时必须至少选择一个集群；空列表不是通配。
            </p>
          ) : null}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            取消
          </Button>
          <Button
            disabled={
              mutation.isPending ||
              (permission !== "none" && clusters.length === 0)
            }
            onClick={() => mutation.mutate()}
          >
            {mutation.isPending ? "保存中…" : "保存"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

function ToolList({ tools }: { tools: ToolEntry[] }) {
  return (
    <ul className="flex flex-col divide-y rounded-md border">
      {tools.map((tool) => (
        <li
          key={tool.name}
          className="flex flex-col gap-1 px-3 py-2 sm:flex-row sm:items-baseline sm:gap-4"
        >
          <code className="text-foreground bg-muted w-fit shrink-0 rounded px-1.5 py-0.5 text-xs font-medium">
            {tool.name}
          </code>
          <span className="text-muted-foreground text-sm">{tool.description}</span>
        </li>
      ))}
    </ul>
  )
}
