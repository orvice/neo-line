import { useEffect, useMemo, useRef, useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import {
  AlertTriangle,
  CheckCircle2,
  Eye,
  EyeOff,
  FileUp,
  LoaderCircle,
  ShieldAlert,
  XCircle,
} from "lucide-react"
import { toast } from "sonner"

import { ApiError } from "@/lib/api"
import {
  createKubernetesCluster,
  kubernetesQueryKeys,
  parseKubeconfigContexts,
  testKubernetesClusterConnection,
  updateKubernetesCluster,
} from "@/lib/kubernetes-api"
import {
  kubernetesAuthTypes,
  kubernetesClusterIDError,
} from "@/lib/kubernetes-ui"
import type {
  KubernetesAuthType,
  KubernetesClusterConfig,
  KubernetesClusterInput,
  KubernetesClusterTestResult,
} from "@/lib/types"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Switch } from "@/components/ui/switch"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"

// The cluster connection form.
//
// Credentials live only in this component's state and are cleared when it closes.
// They are never written to the URL, localStorage or a console log, and the form
// never receives a stored credential to display: the server returns only booleans,
// so an edit shows "已配置" rather than a masked value that was actually present.

interface KubernetesClusterFormProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  cluster?: KubernetesClusterConfig
}

interface FormState {
  id: string
  name: string
  enabled: boolean
  authType: KubernetesAuthType
  kubeconfigContext: string
  kubeconfig: string
  apiServer: string
  caCert: string
  bearerToken: string
  clientCert: string
  clientKey: string
  insecureSkipTlsVerify: boolean
}

// The file input accepts the usual kubeconfig names. The content is read as text
// and pasted into the same field a manual paste uses, so there is exactly one
// submission path and no server-side file reference is ever involved.
const KUBECONFIG_ACCEPT = ".yaml,.yml,.kubeconfig,.conf,.txt,text/*"

function emptyForm(): FormState {
  return {
    id: "",
    name: "",
    enabled: true,
    authType: "kubeconfig",
    kubeconfigContext: "",
    kubeconfig: "",
    apiServer: "",
    caCert: "",
    bearerToken: "",
    clientCert: "",
    clientKey: "",
    insecureSkipTlsVerify: false,
  }
}

// toFormState seeds the form from a stored cluster.
//
// No credential is ever copied in: every credential field starts empty, which is
// exactly the "keep what is stored" value the server reads on an edit. A
// placeholder states whether one is stored instead.
function toFormState(cluster?: KubernetesClusterConfig): FormState {
  if (!cluster) return emptyForm()
  return {
    id: cluster.id,
    name: cluster.name,
    enabled: cluster.enabled,
    authType: cluster.auth_type,
    kubeconfigContext: cluster.kubeconfig_context ?? "",
    kubeconfig: "",
    apiServer: cluster.server_host,
    caCert: "",
    bearerToken: "",
    clientCert: "",
    clientKey: "",
    insecureSkipTlsVerify: cluster.insecure_skip_tls_verify,
  }
}

function SecretInput({
  id,
  value,
  onChange,
  placeholder,
  disabled,
}: {
  id: string
  value: string
  onChange: (value: string) => void
  placeholder?: string
  disabled?: boolean
}) {
  const [visible, setVisible] = useState(false)
  return (
    <div className="relative flex items-center">
      <Input
        id={id}
        type={visible ? "text" : "password"}
        value={value}
        onChange={(event) => onChange(event.target.value)}
        placeholder={placeholder}
        className="pr-9"
        // autoComplete="new-password" stops a browser from autofilling a stored
        // credential into a field that means "leave the stored one alone".
        autoComplete="new-password"
        spellCheck={false}
        disabled={disabled}
      />
      <button
        type="button"
        onClick={() => setVisible((current) => !current)}
        className="text-muted-foreground hover:text-foreground absolute right-2.5 focus:outline-none"
        tabIndex={-1}
        title={visible ? "隐藏" : "显示"}
      >
        {visible ? <EyeOff className="size-4" /> : <Eye className="size-4" />}
      </button>
    </div>
  )
}

// ProbeResult renders the outcome of one connection test.
//
// A failed probe is shown as a result with its controlled summary, not as a form
// error: the operator asked whether the cluster is reachable, and "no, and here is
// why" is the answer.
function ProbeResult({ result }: { result: KubernetesClusterTestResult }) {
  if (result.reachable) {
    return (
      <div className="flex flex-col gap-1 rounded-md border border-emerald-500/40 bg-emerald-500/10 p-3 text-sm">
        <div className="flex items-center gap-2 font-medium text-emerald-700 dark:text-emerald-400">
          <CheckCircle2 className="size-4" />
          连接成功
        </div>
        <div className="text-muted-foreground flex flex-wrap gap-x-4 gap-y-1 text-xs">
          {result.server_version ? <span>K8s 版本 {result.server_version}</span> : null}
          {result.server_host ? (
            <span className="font-mono">{result.server_host}</span>
          ) : null}
        </div>
      </div>
    )
  }
  return (
    <div className="flex flex-col gap-1 rounded-md border border-destructive/40 bg-destructive/10 p-3 text-sm">
      <div className="text-destructive flex items-center gap-2 font-medium">
        <XCircle className="size-4" />
        连接失败
      </div>
      <p className="text-muted-foreground text-xs">
        {result.error_summary || "集群未响应探测请求"}
      </p>
      {result.server_host ? (
        <p className="text-muted-foreground font-mono text-xs">{result.server_host}</p>
      ) : null}
    </div>
  )
}

export function KubernetesClusterForm({
  open,
  onOpenChange,
  cluster,
}: KubernetesClusterFormProps) {
  const queryClient = useQueryClient()
  const isEdit = Boolean(cluster)
  const [form, setForm] = useState<FormState>(toFormState(cluster))
  const [probe, setProbe] = useState<KubernetesClusterTestResult | undefined>()
  const [contexts, setContexts] = useState<string[]>([])
  const [currentContext, setCurrentContext] = useState("")
  const [contextError, setContextError] = useState("")
  const [parsing, setParsing] = useState(false)
  const fileInputRef = useRef<HTMLInputElement>(null)

  // Reset on open so a cancelled edit never leaves a credential in state for the
  // next dialog to inherit.
  useEffect(() => {
    if (!open) return
    setForm(toFormState(cluster))
    setProbe(undefined)
    setContexts([])
    setCurrentContext("")
    setContextError("")
  }, [open, cluster])

  // A probe result belongs to the submission it was run against. Any change to a
  // connection field invalidates it, so a stale "连接成功" cannot be read as
  // approval of a form the operator has since changed.
  useEffect(() => {
    setProbe(undefined)
  }, [
    form.authType,
    form.apiServer,
    form.kubeconfig,
    form.caCert,
    form.bearerToken,
    form.clientCert,
    form.clientKey,
    form.insecureSkipTlsVerify,
    form.kubeconfigContext,
  ])

  // Parsing is debounced and only fires for a kubeconfig tab with content, so
  // typing does not produce a request per keystroke. The document is sent to the
  // server, which applies the same safety scan the save does.
  useEffect(() => {
    if (form.authType !== "kubeconfig") return
    const document = form.kubeconfig.trim()
    if (document === "") {
      setContexts([])
      setCurrentContext("")
      setContextError("")
      return
    }
    let cancelled = false
    setParsing(true)
    const timer = setTimeout(() => {
      parseKubeconfigContexts(document)
        .then((result) => {
          if (cancelled) return
          setContexts(result.contexts.map((context) => context.name))
          setCurrentContext(result.current_context ?? "")
          setContextError("")
          // An untouched selection follows the document's current-context, which
          // is what an empty value means to the server.
          setForm((current) =>
            current.kubeconfigContext && !result.contexts.some((c) => c.name === current.kubeconfigContext)
              ? { ...current, kubeconfigContext: "" }
              : current
          )
        })
        .catch((error) => {
          if (cancelled) return
          setContexts([])
          setCurrentContext("")
          setContextError(
            error instanceof ApiError ? error.message : "解析 kubeconfig 失败"
          )
        })
        .finally(() => {
          if (!cancelled) setParsing(false)
        })
    }, 400)
    return () => {
      cancelled = true
      clearTimeout(timer)
      setParsing(false)
    }
  }, [form.authType, form.kubeconfig])

  const idError = isEdit ? undefined : kubernetesClusterIDError(form.id)

  // The submission. Empty credential fields are omitted rather than sent as "",
  // so the server's "empty means keep the stored value" rule is what an untouched
  // edit field actually means.
  //
  // The endpoint and the TLS opt-out follow the same rule, but they need an extra
  // step because they are seeded from the stored record rather than left blank:
  // sending the seeded value would look like a change. They are therefore compared
  // against the stored cluster and included only when the operator actually altered
  // them, which is what keeps a pure rename or enable-toggle probe-free.
  const input = useMemo<KubernetesClusterInput>(() => {
    const base: KubernetesClusterInput = {
      id: form.id.trim(),
      name: form.name.trim(),
      enabled: form.enabled,
      auth_type: form.authType,
      kubeconfig_context: form.kubeconfigContext.trim(),
    }
    if (form.authType === "kubeconfig") {
      if (form.kubeconfig.trim()) base.kubeconfig = form.kubeconfig
      return base
    }

    // The endpoint is only sent when it differs from the stored one. On a create
    // there is nothing stored, so any non-empty value is sent.
    const trimmedServer = form.apiServer.trim()
    const storedServer = cluster?.server_host?.trim() ?? ""
    if (trimmedServer && trimmedServer !== storedServer) base.api_server = trimmedServer

    // The TLS opt-out is only sent when it differs from the stored value for the
    // *same* auth type. On a create, sending false is harmless (verification is the
    // default), but sending nothing is cleaner: the server then resolves it to
    // false.
    //
    // When the operator switches auth type the comparison is meaningless: the
    // stored value belongs to the previous connection, and the server deliberately
    // does not inherit it. Treating it as a change would send nothing and leave the
    // server to resolve the flag from a record it has just cleared, which is
    // correct but hides the operator's intent; treating it as a create states it
    // explicitly, so the new connection's TLS posture is what the switch shows.
    const sameAuthType = !!cluster && form.authType === cluster.auth_type
    if (sameAuthType) {
      if (form.insecureSkipTlsVerify !== cluster.insecure_skip_tls_verify) {
        base.insecure_skip_tls_verify = form.insecureSkipTlsVerify
      }
    } else if (form.insecureSkipTlsVerify) {
      base.insecure_skip_tls_verify = true
    }

    if (form.authType === "api_server_token") {
      if (form.bearerToken.trim()) base.bearer_token = form.bearerToken
      if (form.caCert.trim()) base.ca_cert = form.caCert
      return base
    }
    if (form.clientCert.trim()) base.client_cert = form.clientCert
    if (form.clientKey.trim()) base.client_key = form.clientKey
    if (form.caCert.trim()) base.ca_cert = form.caCert
    return base
  }, [form, cluster])

  // A draft test needs a complete connection; an edit test may send only the
  // fields being rotated, with the rest falling back to the stored record.
  const canTest = useMemo(() => {
    if (form.authType === "kubeconfig") {
      if (isEdit && !form.kubeconfig.trim()) return true // probe the stored document
      return form.kubeconfig.trim() !== ""
    }
    if (form.apiServer.trim() === "") return false
    if (form.authType === "api_server_token") {
      return isEdit || form.bearerToken.trim() !== ""
    }
    return isEdit || (form.clientCert.trim() !== "" && form.clientKey.trim() !== "")
  }, [form, isEdit])

  const testMutation = useMutation({
    mutationFn: () =>
      testKubernetesClusterConnection({
        // A create sends no cluster_id: the draft is probed exactly as submitted.
        clusterId: isEdit ? cluster?.id : undefined,
        authType: form.authType,
        kubeconfigContext: form.kubeconfigContext.trim(),
        connection: input,
      }),
    onSuccess: (result) => setProbe(result),
    onError: (error) => {
      toast.error(
        error instanceof ApiError ? error.message : "测试连接失败"
      )
    },
  })

  const saveMutation = useMutation({
    mutationFn: () =>
      isEdit
        ? updateKubernetesCluster(cluster!.id, input)
        : createKubernetesCluster(input),
    onSuccess: () => {
      // Both caches are invalidated: clusterConfigs is this page, and clusters is
      // the browser's dropdown plus the MCP token's allowed_clusters picker. A
      // create or delete changes which clusters exist, so leaving either stale
      // would show a cluster that is gone or hide one just added.
      queryClient.invalidateQueries({ queryKey: kubernetesQueryKeys.clusterConfigs })
      queryClient.invalidateQueries({ queryKey: kubernetesQueryKeys.clusters })
      toast.success(isEdit ? "集群连接已更新" : "集群连接已创建")
      onOpenChange(false)
    },
    onError: (error) => {
      toast.error(error instanceof ApiError ? error.message : "保存失败")
    },
  })

  function readFile(file: File) {
    const reader = new FileReader()
    reader.onload = () => {
      const text = typeof reader.result === "string" ? reader.result : ""
      // The text goes into the same field a manual paste uses. Nothing about the
      // file's path is sent: the server has no field for one.
      setForm((current) => ({ ...current, kubeconfig: text, kubeconfigContext: "" }))
    }
    reader.onerror = () => toast.error("读取文件失败")
    reader.readAsText(file)
  }

  const credentialHint = isEdit
    ? "凭据字段留空表示保留原凭据；填写新凭据将在校验通过后轮换。切换连接方式必须重新填写新方式的凭据。"
    : "凭据仅在保存时提交，保存后无法再次查看明文。"

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[88vh] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{isEdit ? "编辑集群连接" : "添加集群"}</DialogTitle>
          <DialogDescription>
            {isEdit
              ? "修改名称、启停或轮换凭据。仅修改名称或启停不会触发在线探测，因此失联集群仍可被停用。"
              : "连接会在保存前执行一次在线探测；无法连通的配置不会被保存。"}
          </DialogDescription>
        </DialogHeader>
        <form
          className="flex flex-col gap-4"
          onSubmit={(event) => {
            event.preventDefault()
            if (!isEdit && idError) {
              toast.error(idError)
              return
            }
            saveMutation.mutate()
          }}
        >
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="flex flex-col gap-2">
              <Label htmlFor="k8s-cluster-id">集群 ID</Label>
              <Input
                id="k8s-cluster-id"
                value={form.id}
                onChange={(event) =>
                  setForm({ ...form, id: event.target.value })
                }
                placeholder="air"
                className="font-mono"
                readOnly={isEdit}
                disabled={isEdit}
                required
                aria-invalid={Boolean(idError)}
              />
              <p className="text-muted-foreground text-xs">
                {isEdit
                  ? "集群 ID 创建后不可修改；它是 URL 段与 MCP allowed_clusters 的取值。"
                  : "小写字母、数字与 . _ -，以字母或数字开头，最长 63 字符；创建后不可修改。"}
              </p>
              {idError ? (
                <p className="text-destructive text-xs">{idError}</p>
              ) : null}
            </div>
            <div className="flex flex-col gap-2">
              <Label htmlFor="k8s-cluster-name">展示名称</Label>
              <Input
                id="k8s-cluster-name"
                value={form.name}
                onChange={(event) =>
                  setForm({ ...form, name: event.target.value })
                }
                placeholder="生产集群"
                required
              />
              <p className="text-muted-foreground text-xs">
                显示在集群选择器与列表中的名称，可随时修改。
              </p>
            </div>
          </div>

          <div className="flex items-center justify-between rounded-md border p-3">
            <div className="flex flex-col gap-0.5">
              <Label htmlFor="k8s-cluster-enabled">启用连接</Label>
              <p className="text-muted-foreground text-xs">
                停用后保留凭据，但不再构建客户端，所有请求 fail-closed。
              </p>
            </div>
            <Switch
              id="k8s-cluster-enabled"
              checked={form.enabled}
              onCheckedChange={(checked) => setForm({ ...form, enabled: checked })}
            />
          </div>

          <div className="flex flex-col gap-2">
            <Label>连接方式</Label>
            <Tabs
              value={form.authType}
              onValueChange={(value) =>
                setForm({ ...form, authType: value as KubernetesAuthType })
              }
              className="gap-3"
            >
              <TabsList className="flex h-auto w-full flex-wrap justify-start">
                {kubernetesAuthTypes.map((meta) => (
                  <TabsTrigger key={meta.value} value={meta.value} className="text-xs">
                    {meta.label}
                  </TabsTrigger>
                ))}
              </TabsList>
              <p className="text-muted-foreground text-xs">
                {kubernetesAuthTypes.find((meta) => meta.value === form.authType)?.hint}
              </p>

              <TabsContent value="kubeconfig" className="flex flex-col gap-3">
                <div className="flex flex-wrap items-center gap-2">
                  <input
                    ref={fileInputRef}
                    type="file"
                    accept={KUBECONFIG_ACCEPT}
                    className="hidden"
                    onChange={(event) => {
                      const file = event.target.files?.[0]
                      if (file) readFile(file)
                      // Reset so selecting the same file again re-reads it.
                      event.target.value = ""
                    }}
                  />
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => fileInputRef.current?.click()}
                  >
                    <FileUp className="size-4" />
                    上传 kubeconfig 文件
                  </Button>
                  <span className="text-muted-foreground text-xs">
                    或直接粘贴到下方文本框
                  </span>
                </div>
                <textarea
                  value={form.kubeconfig}
                  onChange={(event) =>
                    setForm({ ...form, kubeconfig: event.target.value })
                  }
                  placeholder={
                    isEdit
                      ? "留空保留现有 kubeconfig；粘贴新文档以轮换"
                      : "粘贴完整 kubeconfig 内容…"
                  }
                  spellCheck={false}
                  className="border-input focus-visible:border-ring focus-visible:ring-ring/50 min-h-[140px] w-full rounded-md border bg-transparent p-3 font-mono text-xs shadow-xs outline-none focus-visible:ring-[3px]"
                />
                <p className="text-muted-foreground text-xs">
                  仅接受内联凭据（<code>*-data</code>、<code>token</code>）。包含{" "}
                  <code>exec</code>、<code>auth-provider</code>、<code>tokenFile</code>{" "}
                  或 <code>certificate-authority</code> / <code>client-certificate</code> /{" "}
                  <code>client-key</code> 本地路径的文档会被拒绝。
                </p>

                {parsing ? (
                  <div className="text-muted-foreground flex items-center gap-2 text-xs">
                    <LoaderCircle className="size-3.5 animate-spin" />
                    解析 context…
                  </div>
                ) : contextError ? (
                  <div className="text-destructive flex items-start gap-2 text-xs">
                    <ShieldAlert className="mt-0.5 size-3.5 shrink-0" />
                    <span>{contextError}</span>
                  </div>
                ) : contexts.length > 0 ? (
                  <div className="flex flex-col gap-2">
                    <Label htmlFor="k8s-cluster-context">Kubeconfig Context</Label>
                    <Select
                      value={form.kubeconfigContext || "__current__"}
                      onValueChange={(value) =>
                        setForm({
                          ...form,
                          kubeconfigContext: value === "__current__" ? "" : value,
                        })
                      }
                    >
                      <SelectTrigger id="k8s-cluster-context" className="w-full">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="__current__">
                          使用文档 current-context
                          {currentContext ? `（${currentContext}）` : ""}
                        </SelectItem>
                        {contexts.map((name) => (
                          <SelectItem key={name} value={name}>
                            {name}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                    <p className="text-muted-foreground text-xs">
                      指定不存在的 context 会被拒绝，不会回退到 current-context。
                    </p>
                  </div>
                ) : null}
              </TabsContent>

              <TabsContent value="api_server_token" className="flex flex-col gap-3">
                <div className="flex flex-col gap-2">
                  <Label htmlFor="k8s-api-server">API Server</Label>
                  <Input
                    id="k8s-api-server"
                    value={form.apiServer}
                    onChange={(event) =>
                      setForm({ ...form, apiServer: event.target.value })
                    }
                    placeholder="https://10.0.0.1:6443"
                    className="font-mono"
                  />
                  <p className="text-muted-foreground text-xs">
                    仅 http/https，禁止含用户名密码（userinfo）、查询参数或片段。
                    {isEdit
                      ? " 修改地址会触发一次在线探测，探测失败不会覆盖当前连接。"
                      : ""}
                  </p>
                </div>
                <div className="flex flex-col gap-2">
                  <Label htmlFor="k8s-bearer-token">
                    Bearer Token
                    {isEdit ? "（留空保留原凭据）" : ""}
                  </Label>
                  <SecretInput
                    id="k8s-bearer-token"
                    value={form.bearerToken}
                    onChange={(value) => setForm({ ...form, bearerToken: value })}
                    placeholder={isEdit ? "输入新 Token 以轮换…" : "服务账号 Token"}
                  />
                </div>
              </TabsContent>

              <TabsContent
                value="api_server_client_cert"
                className="flex flex-col gap-3"
              >
                <div className="flex flex-col gap-2">
                  <Label htmlFor="k8s-mtls-api-server">API Server</Label>
                  <Input
                    id="k8s-mtls-api-server"
                    value={form.apiServer}
                    onChange={(event) =>
                      setForm({ ...form, apiServer: event.target.value })
                    }
                    placeholder="https://10.0.0.1:6443"
                    className="font-mono"
                  />
                  <p className="text-muted-foreground text-xs">
                    仅 http/https，禁止含用户名密码（userinfo）、查询参数或片段。
                    {isEdit
                      ? " 修改地址会触发一次在线探测，探测失败不会覆盖当前连接。"
                      : ""}
                  </p>
                </div>
                <div className="flex flex-col gap-2">
                  <Label htmlFor="k8s-client-cert">
                    客户端证书（PEM）
                    {isEdit ? "（留空保留原凭据）" : ""}
                  </Label>
                  <textarea
                    id="k8s-client-cert"
                    value={form.clientCert}
                    onChange={(event) =>
                      setForm({ ...form, clientCert: event.target.value })
                    }
                    placeholder={
                      isEdit ? "留空保留原证书…" : "-----BEGIN CERTIFICATE-----"
                    }
                    spellCheck={false}
                    className="border-input focus-visible:border-ring focus-visible:ring-ring/50 min-h-[100px] w-full rounded-md border bg-transparent p-3 font-mono text-xs shadow-xs outline-none focus-visible:ring-[3px]"
                  />
                </div>
                <div className="flex flex-col gap-2">
                  <Label htmlFor="k8s-client-key">
                    客户端私钥（PEM）
                    {isEdit ? "（留空保留原凭据）" : ""}
                  </Label>
                  <textarea
                    id="k8s-client-key"
                    value={form.clientKey}
                    onChange={(event) =>
                      setForm({ ...form, clientKey: event.target.value })
                    }
                    placeholder={
                      isEdit ? "留空保留原私钥…" : "-----BEGIN EC PRIVATE KEY-----"
                    }
                    spellCheck={false}
                    className="border-input focus-visible:border-ring focus-visible:ring-ring/50 min-h-[100px] w-full rounded-md border bg-transparent p-3 font-mono text-xs shadow-xs outline-none focus-visible:ring-[3px]"
                  />
                </div>
                <p className="text-muted-foreground text-xs">
                  证书与私钥必须配对；只填写其中一个会被拒绝。
                </p>
              </TabsContent>
            </Tabs>

            {form.authType !== "kubeconfig" ? (
              <>
                <div className="flex flex-col gap-2">
                  <Label htmlFor="k8s-ca-cert">
                    CA 证书（可选）
                    {isEdit ? "（留空保留原 CA）" : ""}
                  </Label>
                  <textarea
                    id="k8s-ca-cert"
                    value={form.caCert}
                    onChange={(event) =>
                      setForm({ ...form, caCert: event.target.value })
                    }
                    placeholder="PEM 文本或 base64 编码的 PEM；留空使用系统根证书"
                    spellCheck={false}
                    className="border-input focus-visible:border-ring focus-visible:ring-ring/50 min-h-[80px] w-full rounded-md border bg-transparent p-3 font-mono text-xs shadow-xs outline-none focus-visible:ring-[3px]"
                  />
                </div>

                <div
                  className={
                    form.insecureSkipTlsVerify
                      ? "flex items-start justify-between gap-3 rounded-md border border-amber-500/50 bg-amber-500/10 p-3"
                      : "flex items-start justify-between gap-3 rounded-md border p-3"
                  }
                >
                  <div className="flex flex-col gap-1">
                    <Label htmlFor="k8s-insecure">
                      跳过 TLS 证书校验（insecure_skip_tls_verify）
                    </Label>
                    <p className="text-muted-foreground text-xs">
                      默认关闭。与 CA 证书互斥，两者同时提供会被拒绝。
                    </p>
                    {isEdit ? (
                      <p className="text-muted-foreground text-xs">
                        不修改此开关即保持已存设置（不会触发重新探测）；改动它等同于一次
                        TLS 变更，保存前会执行在线探测。
                      </p>
                    ) : null}
                    {form.insecureSkipTlsVerify ? (
                      <p className="flex items-start gap-1.5 text-xs font-medium text-amber-700 dark:text-amber-400">
                        <AlertTriangle className="mt-0.5 size-3.5 shrink-0" />
                        风险提示：关闭校验后，任何能劫持该地址的一方都可冒充集群，
                        凭据与返回数据都可能被窃取或篡改。仅在可信网络内、且确认无法使用
                        CA 时临时开启。
                      </p>
                    ) : null}
                  </div>
                  <Switch
                    id="k8s-insecure"
                    checked={form.insecureSkipTlsVerify}
                    onCheckedChange={(checked) =>
                      setForm({ ...form, insecureSkipTlsVerify: checked })
                    }
                  />
                </div>
              </>
            ) : null}
          </div>

          <div className="bg-muted/40 flex flex-col gap-2 rounded-md p-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <p className="text-muted-foreground text-xs">{credentialHint}</p>
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => testMutation.mutate()}
                disabled={testMutation.isPending || !canTest}
              >
                {testMutation.isPending ? (
                  <LoaderCircle className="size-4 animate-spin" />
                ) : (
                  <ShieldAlert className="size-4" />
                )}
                测试连接
              </Button>
            </div>
            {probe ? <ProbeResult result={probe} /> : null}
          </div>

          <DialogFooter>
            <Button
              type="button"
              variant="outline"
              onClick={() => onOpenChange(false)}
            >
              取消
            </Button>
            <Button
              type="submit"
              disabled={
                saveMutation.isPending ||
                form.name.trim() === "" ||
                (!isEdit && Boolean(idError))
              }
            >
              {saveMutation.isPending ? "保存中…" : "保存"}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

// KubernetesAuthTypeBadge renders the connection method for the list.
export function KubernetesAuthTypeBadge({ authType }: { authType: string }) {
  const meta = kubernetesAuthTypes.find((entry) => entry.value === authType)
  return <Badge variant="outline">{meta?.shortLabel ?? authType}</Badge>
}
