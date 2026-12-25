import { useMemo, useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import {
  AlertTriangle,
  CheckCircle2,
  CircleSlash,
  Clock,
  HelpCircle,
  Loader2,
  RefreshCw,
  Settings2,
  ShieldAlert,
} from "lucide-react"
import { toast } from "sonner"

import { api, ApiError } from "@/lib/api"
import type {
  IPRotationConfig,
  IPRotationCurrentIP,
  IPRotationOperation,
  IPRotationOperationStatus,
  IPRotationPreflight,
  IPRotationPreflightIssue,
  IPRotationVerification,
} from "@/lib/types"
import { formatTime } from "@/lib/format"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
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

// The rotation lifecycle has seven terminal or in-flight states. They are
// deliberately distinct: "the provider answered 2xx" is not success, so the UI
// never collapses "address changed but service unrecovered" into "changed".
const statusLabels: Record<IPRotationOperationStatus, string> = {
  accepted: "进行中",
  changed: "成功",
  unchanged: "确认未变化",
  outcome_unknown: "结果未知",
  recovery_failed: "恢复失败",
  failed: "明确失败",
  service_unrecovered: "IP 已变，服务未恢复",
  unspecified: "未知",
}

const issueLabels: Record<IPRotationPreflightIssue, string> = {
  config_missing: "尚未配置换 IP",
  config_disabled: "换 IP 已停用",
  config_incomplete: "配置不完整（缺少端点）",
  server_disabled: "Server 已停用",
  current_ip_unset: "尚未记录当前公网 IPv4",
  current_ip_unverified: "当前公网 IPv4 待重新确认",
  operation_in_flight: "已有进行中的换 IP 操作",
  credential_unavailable: "凭据引用当前不可用",
  unspecified: "未知阻塞原因",
}

const verificationLabels: Record<string, string> = {
  provider_accepted: "服务商已受理",
  public_ip_changed: "公网 IP 已变化",
  ddns_converged: "DDNS 已收敛",
  service_recovered: "业务 HTTPS/TLS 已恢复",
}

const verificationStates: Record<string, string> = {
  pending: "等待验证",
  passed: "通过",
  failed: "未通过",
  skipped: "不适用",
  inconclusive: "未得出结论",
  unspecified: "未知",
}

function statusVariant(
  status: IPRotationOperationStatus
): "default" | "secondary" | "destructive" | "outline" {
  switch (status) {
    case "changed":
      return "secondary"
    case "failed":
    case "service_unrecovered":
    case "recovery_failed":
      return "destructive"
    case "outcome_unknown":
      return "outline"
    default:
      return "default"
  }
}

function isInFlight(op: IPRotationOperation): boolean {
  return op.status === "accepted" || op.status === "outcome_unknown"
}

export function IPRotationPanel({
  serverId,
  canView,
  canConfigure,
  canExecute,
}: {
  serverId: string
  canView: boolean
  canConfigure: boolean
  canExecute: boolean
}) {
  const queryClient = useQueryClient()
  const [showConfig, setShowConfig] = useState(false)

  const configQuery = useQuery({
    queryKey: ["ip-rotation", serverId],
    queryFn: () => api.getIPRotation(serverId),
    enabled: canView,
    refetchInterval: (query) => {
      if (!canView) return false
      const data = query.state.data
      if (!data?.config) return false
      return 4000
    },
  })
  const operationsQuery = useQuery({
    queryKey: ["ip-rotation-operations", serverId],
    queryFn: () => api.listIPRotationOperations(serverId, { page_size: 20 }),
    enabled: canView,
    refetchInterval: (query) => {
      if (!canView) return false
      const ops = query.state.data?.operations ?? []
      return ops.some(isInFlight) ? 3000 : false
    },
  })

  const config = configQuery.data?.config
  const currentIP = configQuery.data?.current_ip
  const operations = operationsQuery.data?.operations ?? []
  const inFlight = useMemo(() => operations.find(isInFlight), [operations])

  if (!canView) {
    return (
      <Card>
        <CardContent className="p-6">
          <Callout tone="info" icon={<HelpCircle className="size-4" />}>
            当前账号没有 IP 轮换访问权限（需要管理员或对应的 IP 轮换查看/配置/执行角色）。公开服务器状态不授予查看、配置或执行换 IP 的权限。
          </Callout>
        </CardContent>
      </Card>
    )
  }

  if (configQuery.isLoading) {
    return <div className="text-muted-foreground py-10 text-center">加载中…</div>
  }
  if (configQuery.isError) {
    return (
      <div className="text-destructive py-10 text-center">
        {configQuery.error instanceof ApiError ? configQuery.error.message : "加载失败"}
      </div>
    )
  }

  return (
    <div className="flex flex-col gap-4">
      <Card>
        <CardHeader>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <CardTitle className="flex items-center gap-2 text-base">
              <RefreshCw className="size-4" />
              换 IP 状态
            </CardTitle>
            {canConfigure && (
              <Button variant="outline" size="sm" onClick={() => setShowConfig((v) => !v)}>
                <Settings2 />
                {showConfig ? "收起配置" : "编辑配置"}
              </Button>
            )}
          </div>
        </CardHeader>
        <CardContent className="flex flex-col gap-4">
          <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
            <InfoTile label="配置状态" value={configStatusText(config)} />
            <InfoTile label="当前公网 IPv4" value={currentIP?.address || "未记录"} mono />
            <InfoTile label="IP 可信度" value={ipStateText(currentIP?.state)} />
            <InfoTile
              label="服务商端点"
              value={config?.endpoint_configured ? config.endpoint_host || "已配置" : "未配置"}
            />
          </div>

          {currentIP?.state === "unverified" && (
            <Callout tone="warning" icon={<ShieldAlert className="size-4" />}>
              当前记录的公网 IPv4 已不可信（上次操作结果不明或恢复失败）。请先核实服务器真实公网地址并重新确认，才能再次发起换 IP。
            </Callout>
          )}

          {config && (
            <div className="text-muted-foreground flex flex-wrap gap-x-6 gap-y-1 text-xs">
              <span>超时：{config.timeout_seconds}s</span>
              <span>成功状态码：{config.success_status_codes.join(", ") || "-"}</span>
              {config.ddns_hostname && <span>DDNS：{config.ddns_hostname}</span>}
              {config.verify_https_host && <span>业务 HTTPS：{config.verify_https_host}</span>}
              <span>验证窗口：{config.verification_timeout_seconds}s</span>
              {config.rotation_group && <span>互斥组：{config.rotation_group}</span>}
              <span>配置版本：{config.revision}</span>
            </div>
          )}
        </CardContent>
      </Card>

      {showConfig && canConfigure && (
        <ConfigForm
          serverId={serverId}
          config={config}
          onSaved={() => {
            setShowConfig(false)
            queryClient.invalidateQueries({ queryKey: ["ip-rotation", serverId] })
          }}
        />
      )}

      <CurrentIPCard
        serverId={serverId}
        currentIP={currentIP}
        inFlight={inFlight}
        canConfigure={canConfigure}
        onChanged={() => queryClient.invalidateQueries({ queryKey: ["ip-rotation", serverId] })}
      />

      {canExecute ? (
        <RotateCard
          serverId={serverId}
          inFlight={inFlight}
          onSubmitted={() => {
            queryClient.invalidateQueries({ queryKey: ["ip-rotation", serverId] })
            queryClient.invalidateQueries({ queryKey: ["ip-rotation-operations", serverId] })
          }}
        />
      ) : (
        <Callout tone="info" icon={<HelpCircle className="size-4" />}>
          当前账号无换 IP 执行权限（需要管理员或 IP 轮换执行角色）。你可以查看当前状态与历史，但无法发起换 IP 或执行核查。
        </Callout>
      )}

      <Card className="py-0">
        <CardHeader>
          <CardTitle className="text-base">操作历史</CardTitle>
        </CardHeader>
        <CardContent className="px-0 pb-0">
          {operationsQuery.isLoading ? (
            <div className="text-muted-foreground p-8 text-center text-sm">加载中…</div>
          ) : operations.length === 0 ? (
            <div className="text-muted-foreground p-8 text-center text-sm">暂无换 IP 记录</div>
          ) : (
            <div className="overflow-x-auto">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>时间</TableHead>
                    <TableHead>状态</TableHead>
                    <TableHead>地址变化</TableHead>
                    <TableHead>验证</TableHead>
                    <TableHead>操作者</TableHead>
                    <TableHead>摘要</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {operations.map((op) => (
                    <TableRow key={op.id}>
                      <TableCell className="whitespace-nowrap text-sm">
                        {formatTime(op.created_at)}
                      </TableCell>
                      <TableCell>
                        <Badge variant={statusVariant(op.status)}>
                          {statusLabels[op.status] ?? op.status}
                        </Badge>
                      </TableCell>
                      <TableCell className="font-mono text-xs whitespace-nowrap">
                        {op.previous_ip}
                        {op.result_ip ? ` → ${op.result_ip}` : ""}
                      </TableCell>
                      <TableCell>
                        <VerificationBadges verifications={op.verifications ?? []} />
                      </TableCell>
                      <TableCell className="text-muted-foreground text-xs">
                        <div>{op.authorization.authorized_by || op.authorization.actor}</div>
                        {op.authorization.source && <div>来源：{op.authorization.source}</div>}
                      </TableCell>
                      <TableCell className="text-muted-foreground max-w-[280px] text-xs">
                        {op.summary || "-"}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </div>
          )}
        </CardContent>
      </Card>
    </div>
  )
}

function ConfigForm({
  serverId,
  config,
  onSaved,
}: {
  serverId: string
  config?: IPRotationConfig
  onSaved: () => void
}) {
  const [enabled, setEnabled] = useState(config?.enabled ?? false)
  const [endpointURL, setEndpointURL] = useState("")
  const [credentialRef, setCredentialRef] = useState(config?.credential_ref ?? "")
  const [timeoutSeconds, setTimeoutSeconds] = useState(config?.timeout_seconds || 15)
  const [successCodes, setSuccessCodes] = useState(
    (config?.success_status_codes ?? [200]).join(",")
  )
  const [responseIPField, setResponseIPField] = useState(config?.response_ip_field ?? "")
  const [ddnsHostname, setDDNSHostname] = useState(config?.ddns_hostname ?? "")
  const [rotationGroup, setRotationGroup] = useState(config?.rotation_group ?? "")
  const [verifyURL, setVerifyURL] = useState("")
  const [clearVerifyURL, setClearVerifyURL] = useState(false)
  const [verifyTimeout, setVerifyTimeout] = useState(
    config?.verification_timeout_seconds || 300
  )
  const [verifyInterval, setVerifyInterval] = useState(
    config?.verification_interval_seconds || 10
  )

  const mutation = useMutation({
    mutationFn: () =>
      api.upsertIPRotationConfig({
        server_id: serverId,
        enabled,
        credential_ref: credentialRef.trim() || undefined,
        endpoint_url: endpointURL.trim() || undefined,
        timeout_seconds: timeoutSeconds,
        success_status_codes: successCodes
          .split(",")
          .map((c) => Number(c.trim()))
          .filter((c) => Number.isFinite(c) && c > 0),
        response_ip_field: responseIPField.trim() || undefined,
        ddns_hostname: ddnsHostname.trim() || undefined,
        rotation_group: rotationGroup.trim() || undefined,
        verify_https_url: verifyURL.trim() || undefined,
        clear_verify_https_url: clearVerifyURL,
        verification_timeout_seconds: verifyTimeout,
        verification_interval_seconds: verifyInterval,
      }),
    onSuccess: () => {
      toast.success("换 IP 配置已保存")
      onSaved()
    },
    onError: (err) =>
      toast.error(err instanceof ApiError ? err.message : "保存失败"),
  })

  const deleteMutation = useMutation({
    mutationFn: () => api.deleteIPRotationConfig(serverId),
    onSuccess: () => {
      toast.success("换 IP 配置已删除")
      onSaved()
    },
    onError: (err) =>
      toast.error(err instanceof ApiError ? err.message : "删除失败"),
  })

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">换 IP 配置</CardTitle>
      </CardHeader>
      <CardContent className="flex flex-col gap-4">
        <p className="text-muted-foreground text-xs">
          端点 URL 与业务 HTTPS URL 是只写字段：保存后只显示主机名，不会再回显完整地址。凭据只保存引用名，
          真实凭据来自部署环境，不写入数据库。
        </p>
        <label className="flex items-center gap-2 text-sm">
          <input
            type="checkbox"
            checked={enabled}
            onChange={(e) => setEnabled(e.target.checked)}
          />
          允许对本 Server 发起换 IP
        </label>
        <div className="grid gap-3 md:grid-cols-2">
          <Field label="服务商端点 URL（只写，留空保留现有）">
            <Input
              value={endpointURL}
              onChange={(e) => setEndpointURL(e.target.value)}
              placeholder="https://provider.example.com/rotate"
            />
          </Field>
          <Field label="凭据引用名">
            <Input
              value={credentialRef}
              onChange={(e) => setCredentialRef(e.target.value)}
              placeholder="tw1-token"
            />
          </Field>
          <Field label="请求超时（秒，1-60）">
            <Input
              type="number"
              min={1}
              max={60}
              value={timeoutSeconds}
              onChange={(e) => setTimeoutSeconds(Number(e.target.value))}
            />
          </Field>
          <Field label="成功状态码（逗号分隔）">
            <Input value={successCodes} onChange={(e) => setSuccessCodes(e.target.value)} />
          </Field>
          <Field label="响应中新 IPv4 的 JSON 字段（可空）">
            <Input
              value={responseIPField}
              onChange={(e) => setResponseIPField(e.target.value)}
              placeholder="data.ip"
            />
          </Field>
          <Field label="DDNS 主机名（可空）">
            <Input
              value={ddnsHostname}
              onChange={(e) => setDDNSHostname(e.target.value)}
              placeholder="tw1.example.com"
            />
          </Field>
          <Field label="互斥组（同一物理机的多个入口填同一个值）">
            <Input
              value={rotationGroup}
              onChange={(e) => setRotationGroup(e.target.value)}
              placeholder="tw1-machine"
            />
          </Field>
          <Field label="业务 HTTPS URL（只写，可空）">
            <Input
              value={verifyURL}
              onChange={(e) => setVerifyURL(e.target.value)}
              placeholder="https://tw1.example.com/health"
            />
          </Field>
          <Field label="验证窗口（秒，30-3600）">
            <Input
              type="number"
              min={30}
              max={3600}
              value={verifyTimeout}
              onChange={(e) => setVerifyTimeout(Number(e.target.value))}
            />
          </Field>
          <Field label="验证间隔（秒，5-300）">
            <Input
              type="number"
              min={5}
              max={300}
              value={verifyInterval}
              onChange={(e) => setVerifyInterval(Number(e.target.value))}
            />
          </Field>
        </div>
        {config?.verify_https_configured && (
          <label className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={clearVerifyURL}
              onChange={(e) => setClearVerifyURL(e.target.checked)}
            />
            清除已配置的业务 HTTPS 校验
          </label>
        )}
        <div className="flex justify-end gap-2">
          {config && (
            <Button
              variant="ghost"
              className="text-destructive"
              onClick={() => deleteMutation.mutate()}
              disabled={deleteMutation.isPending}
            >
              删除配置
            </Button>
          )}
          <Button onClick={() => mutation.mutate()} disabled={mutation.isPending}>
            {mutation.isPending ? "保存中…" : "保存配置"}
          </Button>
        </div>
      </CardContent>
    </Card>
  )
}

function CurrentIPCard({
  serverId,
  currentIP,
  inFlight,
  canConfigure,
  onChanged,
}: {
  serverId: string
  currentIP?: IPRotationCurrentIP
  inFlight?: IPRotationOperation
  canConfigure: boolean
  onChanged: () => void
}) {
  const [address, setAddress] = useState("")
  const mutation = useMutation({
    mutationFn: () => api.setIPRotationCurrentIP(serverId, address.trim()),
    onSuccess: () => {
      toast.success("当前公网 IPv4 已确认")
      setAddress("")
      onChanged()
    },
    onError: (err) =>
      toast.error(err instanceof ApiError ? err.message : "确认失败"),
  })

  if (!canConfigure) return null

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">确认当前公网 IPv4</CardTitle>
      </CardHeader>
      <CardContent className="flex flex-col gap-3">
        <p className="text-muted-foreground text-xs">
          发起换 IP 前，记录的公网 IPv4 必须是「已确认」且与服务器真实地址一致。核实后在这里重新确认。
          {inFlight ? "有进行中的操作时无法修改。" : ""}
        </p>
        <div className="flex flex-wrap items-end gap-3">
          <div className="flex min-w-56 flex-1 flex-col gap-1.5">
            <Label htmlFor="current-ip">公网 IPv4</Label>
            <Input
              id="current-ip"
              value={address}
              onChange={(e) => setAddress(e.target.value)}
              placeholder={currentIP?.address || "203.0.113.10"}
              className="font-mono"
            />
          </div>
          <Button
            onClick={() => mutation.mutate()}
            disabled={mutation.isPending || Boolean(inFlight) || !address.trim()}
          >
            确认为当前地址
          </Button>
        </div>
      </CardContent>
    </Card>
  )
}

function RotateCard({
  serverId,
  inFlight,
  onSubmitted,
}: {
  serverId: string
  inFlight?: IPRotationOperation
  onSubmitted: () => void
}) {
  const [preflight, setPreflight] = useState<IPRotationPreflight | undefined>()
  const [reason, setReason] = useState("")
  const [idempotencyKey, setIdempotencyKey] = useState(() => crypto.randomUUID().replace(/-/g, ""))

  const preflightMutation = useMutation({
    mutationFn: () => api.preflightIPRotation(serverId),
    onSuccess: (res) => {
      setPreflight(res.preflight)
      if (!res.preflight.eligible) {
        toast.error("当前不满足换 IP 条件")
      }
    },
    onError: (err) =>
      toast.error(err instanceof ApiError ? err.message : "预检失败"),
  })

  const submitMutation = useMutation({
    mutationFn: () => {
      if (!preflight?.confirmation_id || !preflight.expected_previous_ip) {
        throw new Error("确认已失效，请重新预检")
      }
      return api.submitIPRotation(serverId, {
        idempotency_key: idempotencyKey,
        expected_current_ip: preflight.expected_previous_ip,
        reason: reason.trim() || undefined,
        confirmation_id: preflight.confirmation_id,
      })
    },
    onSuccess: (res) => {
      toast.success(res.replayed ? "已存在同一请求，返回原操作" : "换 IP 请求已提交")
      setPreflight(undefined)
      setReason("")
      setIdempotencyKey(crypto.randomUUID().replace(/-/g, ""))
      onSubmitted()
    },
    onError: (err) =>
      toast.error(err instanceof ApiError ? err.message : "提交失败"),
  })

  if (inFlight) {
    return (
      <Card>
        <CardContent className="flex flex-col gap-3 p-6">
          <div className="flex items-center gap-2">
            <Loader2 className="size-4 animate-spin" />
            <span className="font-medium">已有进行中的换 IP 操作</span>
          </div>
          <p className="text-muted-foreground text-sm">
            操作 {inFlight.id} 当前状态：{statusLabels[inFlight.status] ?? inFlight.status}。
            同一服务器（含同一互斥组的其他入口）在它结束前不能发起新的换 IP。
          </p>
          <VerificationList verifications={inFlight.verifications ?? []} />
          <ResolveActions
            serverId={serverId}
            operation={inFlight}
            onResolved={onSubmitted}
          />
        </CardContent>
      </Card>
    )
  }

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">发起换 IP</CardTitle>
      </CardHeader>
      <CardContent className="flex flex-col gap-4">
        {!preflight ? (
          <>
            <p className="text-muted-foreground text-sm">
              换 IP 会改变该服务器的公网 IPv4，现有连接会中断。点击「预检」查看当前地址、目标端点与验证要求，
              再确认提交。
            </p>
            <div className="flex justify-end">
              <Button onClick={() => preflightMutation.mutate()} disabled={preflightMutation.isPending}>
                {preflightMutation.isPending ? "预检中…" : "预检"}
              </Button>
            </div>
          </>
        ) : !preflight.eligible ? (
          <>
            <Callout tone="warning" icon={<AlertTriangle className="size-4" />}>
              当前不满足换 IP 条件：
            </Callout>
            <ul className="text-muted-foreground list-inside list-disc text-sm">
              {preflight.issues.map((issue) => (
                <li key={issue}>{issueLabels[issue] ?? issue}</li>
              ))}
            </ul>
            {preflight.in_flight_operation_id && (
              <p className="text-muted-foreground text-xs">
                进行中的操作：{preflight.in_flight_operation_id}
              </p>
            )}
            <div className="flex justify-end">
              <Button variant="outline" onClick={() => setPreflight(undefined)}>
                关闭
              </Button>
            </div>
          </>
        ) : (
          <>
            <Callout tone="warning" icon={<AlertTriangle className="size-4" />}>
              请确认以下影响后再提交。
            </Callout>
            <div className="grid gap-3 sm:grid-cols-2">
              <InfoTile label="当前公网 IPv4" value={preflight.expected_previous_ip || "-"} mono />
              <InfoTile label="目标端点" value={preflight.target_endpoint_host || "-"} />
              <InfoTile label="DDNS 验证" value={preflight.ddns_hostname || "不验证"} />
              <InfoTile label="业务 HTTPS 验证" value={preflight.verify_https_host || "不验证"} />
            </div>
            {preflight.impact_summary && (
              <p className="text-muted-foreground text-sm">{preflight.impact_summary}</p>
            )}
            <Field label="原因（可选，最多 200 字）">
              <Input value={reason} onChange={(e) => setReason(e.target.value)} maxLength={200} />
            </Field>
            <p className="text-muted-foreground text-xs">
              确认 ID：<span className="font-mono">{preflight.confirmation_id}</span>；有效期至{" "}
              {formatTime(preflight.confirmation_expires_at)}，过期后需重新预检。
            </p>
            <div className="flex justify-end gap-2">
              <Button variant="outline" onClick={() => setPreflight(undefined)}>
                取消
              </Button>
              <Button
                variant="destructive"
                onClick={() => submitMutation.mutate()}
                disabled={submitMutation.isPending}
              >
                {submitMutation.isPending ? "提交中…" : "确认换 IP"}
              </Button>
            </div>
          </>
        )}
      </CardContent>
    </Card>
  )
}

function ResolveActions({
  serverId,
  operation,
  onResolved,
}: {
  serverId: string
  operation: IPRotationOperation
  onResolved: () => void
}) {
  const [observedIP, setObservedIP] = useState("")
  const mutation = useMutation({
    mutationFn: () =>
      api.resolveIPRotationOperation(serverId, operation.id, {
        observed_ip: observedIP.trim() || undefined,
        confirm_observed_ip: Boolean(observedIP.trim()),
      }),
    onSuccess: (res) => {
      toast.success(
        res.resolved ? "已根据只读核查得出结论" : "核查未能得出结论，操作仍在进行中"
      )
      onResolved()
    },
    onError: (err) =>
      toast.error(err instanceof ApiError ? err.message : "核查失败"),
  })

  const giveUpMutation = useMutation({
    mutationFn: () =>
      api.resolveIPRotationOperation(serverId, operation.id, {
        mark_recovery_failed: true,
      }),
    onSuccess: () => {
      toast.success("已标记为恢复失败并释放槽位；当前公网 IPv4 需重新确认")
      onResolved()
    },
    onError: (err) =>
      toast.error(err instanceof ApiError ? err.message : "操作失败"),
  })

  const canMarkRecoveryFailed =
    operation.status === "outcome_unknown" ||
    (operation.status === "accepted" && operation.execution_state === "dispatching")

  return (
    <div className="flex flex-col gap-3 border-t pt-3">
      <p className="text-muted-foreground text-xs">
        核查只做只读观察，不会再次向服务商发送换 IP 请求。若能直接看到服务器当前公网 IPv4，可填写后确认。
      </p>
      <div className="flex flex-wrap items-end gap-3">
        <div className="flex min-w-56 flex-1 flex-col gap-1.5">
          <Label htmlFor="observed-ip">观察到的公网 IPv4（可选）</Label>
          <Input
            id="observed-ip"
            value={observedIP}
            onChange={(e) => setObservedIP(e.target.value)}
            placeholder={operation.previous_ip}
            className="font-mono"
          />
        </div>
        <Button
          variant="outline"
          onClick={() => mutation.mutate()}
          disabled={mutation.isPending || giveUpMutation.isPending}
        >
          {mutation.isPending ? "核查中…" : "只读核查"}
        </Button>
      </div>
      {canMarkRecoveryFailed && (
        <div className="flex flex-wrap items-center justify-between gap-2 border-t pt-2">
          <p className="text-muted-foreground text-xs">
            若无法确认本次换 IP 结果，可将其标记为「恢复失败」以释放槽位；当前公网 IPv4 将保持「待重新确认」，核实并重新确认后才能再次发起换 IP。
          </p>
          <Button
            variant="destructive"
            size="sm"
            onClick={() => giveUpMutation.mutate()}
            disabled={mutation.isPending || giveUpMutation.isPending}
          >
            {giveUpMutation.isPending ? "处理中…" : "标记为恢复失败"}
          </Button>
        </div>
      )}
    </div>
  )
}

function VerificationBadges({ verifications }: { verifications: IPRotationVerification[] }) {
  if (verifications.length === 0) {
    return <span className="text-muted-foreground text-xs">-</span>
  }
  return (
    <div className="flex flex-wrap gap-1">
      {verifications.map((v) => (
        <Badge
          key={v.kind}
          variant={
            v.state === "passed"
              ? "secondary"
              : v.state === "failed"
                ? "destructive"
                : "outline"
          }
          title={`${verificationLabels[v.kind] ?? v.kind}：${verificationStates[v.state] ?? v.state}${v.detail ? ` — ${v.detail}` : ""}`}
        >
          {verificationLabels[v.kind] ?? v.kind}
        </Badge>
      ))}
    </div>
  )
}

function VerificationList({ verifications }: { verifications: IPRotationVerification[] }) {
  if (verifications.length === 0) return null
  return (
    <ul className="flex flex-col gap-1 text-sm">
      {verifications.map((v) => (
        <li key={v.kind} className="flex items-center gap-2">
          {v.state === "passed" ? (
            <CheckCircle2 className="size-3.5 text-emerald-500" />
          ) : v.state === "failed" ? (
            <CircleSlash className="text-destructive size-3.5" />
          ) : (
            <Clock className="text-muted-foreground size-3.5" />
          )}
          <span>{verificationLabels[v.kind] ?? v.kind}</span>
          <span className="text-muted-foreground text-xs">
            {verificationStates[v.state] ?? v.state}
          </span>
          {v.detail && <span className="text-muted-foreground truncate text-xs">— {v.detail}</span>}
        </li>
      ))}
    </ul>
  )
}

function configStatusText(config?: IPRotationConfig): string {
  if (!config) return "未配置"
  if (!config.enabled) return "已配置（停用）"
  if (!config.endpoint_configured) return "已配置（缺端点）"
  return "已启用"
}

function ipStateText(state?: string): string {
  switch (state) {
    case "confirmed":
      return "已确认"
    case "unverified":
      return "待重新确认"
    default:
      return "未记录"
  }
}

function InfoTile({ label, value, mono }: { label: string; value: string; mono?: boolean }) {
  return (
    <div className="bg-muted/40 rounded-md border p-3">
      <div className="text-muted-foreground text-xs">{label}</div>
      <div className={`mt-1 truncate text-sm ${mono ? "font-mono text-xs" : ""}`}>{value}</div>
    </div>
  )
}

function Field({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex flex-col gap-1.5">
      <Label>{label}</Label>
      {children}
    </div>
  )
}

function Callout({
  tone,
  icon,
  children,
}: {
  tone: "warning" | "info"
  icon: React.ReactNode
  children: React.ReactNode
}) {
  const cls =
    tone === "warning"
      ? "border-amber-500/40 bg-amber-500/10"
      : "border-border bg-muted/40"
  return (
    <div className={`flex items-start gap-2 rounded-md border p-3 text-sm ${cls}`}>
      <span className="mt-0.5">{icon}</span>
      <div>{children}</div>
    </div>
  )
}
