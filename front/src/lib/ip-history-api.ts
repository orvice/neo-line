// Client for the admin-only ServerIPHistoryService. It lives beside the main API
// module and reuses its transport, interceptor and error normalization, so the
// generated service stays out of lib/api.ts and the two do not conflict.
import { createClient } from "@connectrpc/connect"
import { timestampDate } from "@bufbuild/protobuf/wkt"
import type { Timestamp } from "@bufbuild/protobuf/wkt"

import { ApiError, call, transport } from "@/lib/api"
import {
  ServerIPHistoryService,
  ChangeSource,
  ServerIPObservationHealth,
  type ServerIPHistoryEntry as PbServerIPHistoryEntry,
  type ServerIPTracker as PbServerIPTracker,
} from "@/gen/neoline/v1/server_ip_history_pb"

const ipHistoryClient = createClient(ServerIPHistoryService, transport)

// ServerIPObservationHealth mirrors the proto enum in the snake_case shape the
// rest of the UI uses. UNSPECIFIED only comes from a tracker that predates the
// field, which is reported as "Unknown" rather than failing.
export type ServerIPObservationHealthValue = "Unknown" | "Healthy" | "Error"

export type ChangeSourceValue = "Unknown"

export interface ServerIPTracker {
  server_id: string
  ddns_host: string
  enabled: boolean
  interval_seconds: number
  /** Last valid observation. A failed lookup never clears these. */
  ipv4_addresses: string[]
  ipv6_addresses: string[]
  health: ServerIPObservationHealthValue
  consecutive_failures: number
  last_error?: string
  last_observed_at?: string
  last_success_at?: string
  last_ttl_seconds: number
  next_sample_at?: string
  created_at?: string
  updated_at?: string
}

export interface ServerIPHistoryEntry {
  id: string
  server_id: string
  ddns_host: string
  previous_ipv4: string[]
  previous_ipv6: string[]
  current_ipv4: string[]
  current_ipv6: string[]
  ttl_seconds: number
  observed_at?: string
  change_source: ChangeSourceValue
  /** Reserved for a future server IP rotation; sampling leaves it empty. */
  operation_id?: string
}

export interface RefreshServerIPResult {
  tracker: ServerIPTracker
  changed: boolean
  history_entry?: ServerIPHistoryEntry
}

export interface ServerIPHistoryPage {
  entries: ServerIPHistoryEntry[]
  next_page_token: string
}

/** Page size used by the panel; the server caps it at 200. */
export const IP_HISTORY_PAGE_SIZE = 20

export const ipHistoryQueryKeys = {
  tracker: (serverId: string) => ["server-ip-tracker", serverId] as const,
  // pageToken is part of the key: without it every page shares one cache entry,
  // so clicking next/previous re-serves page 1 and the pager never moves.
  // The ["server-ip-history", serverId] prefix still invalidates every page.
  history: (serverId: string, operationId: string, pageToken: string) =>
    ["server-ip-history", serverId, operationId, pageToken] as const,
}

function healthFromProto(
  health: ServerIPObservationHealth
): ServerIPObservationHealthValue {
  switch (health) {
    case ServerIPObservationHealth.SERVER_IP_OBSERVATION_HEALTH_HEALTHY:
      return "Healthy"
    case ServerIPObservationHealth.SERVER_IP_OBSERVATION_HEALTH_ERROR:
      return "Error"
    default:
      // UNSPECIFIED predates the field; treat it as "no observation yet".
      return "Unknown"
  }
}

// changeSourceFromProto maps the reserved enum to its display value. Every
// sampled entry is UNKNOWN because sampling carries no external evidence, and
// an unknown future value is also reported as unknown rather than guessed.
function changeSourceFromProto(source: ChangeSource): ChangeSourceValue {
  switch (source) {
    case ChangeSource.UNKNOWN:
      return "Unknown"
    default:
      return "Unknown"
  }
}

function iso(ts?: Timestamp): string | undefined {
  // An absent timestamp decodes as undefined; a zero one means "never".
  if (!ts || (ts.seconds === 0n && ts.nanos === 0)) return undefined
  return timestampDate(ts).toISOString()
}

function trackerFromProto(t: PbServerIPTracker): ServerIPTracker {
  return {
    server_id: t.serverId,
    ddns_host: t.ddnsHost,
    enabled: t.enabled,
    interval_seconds: t.intervalSeconds,
    ipv4_addresses: t.ipv4Addresses,
    ipv6_addresses: t.ipv6Addresses,
    health: healthFromProto(t.health),
    consecutive_failures: t.consecutiveFailures,
    last_error: t.lastError || undefined,
    last_observed_at: iso(t.lastObservedAt),
    last_success_at: iso(t.lastSuccessAt),
    last_ttl_seconds: t.lastTtlSeconds,
    next_sample_at: iso(t.nextSampleAt),
    created_at: iso(t.createdAt),
    updated_at: iso(t.updatedAt),
  }
}

function historyEntryFromProto(e: PbServerIPHistoryEntry): ServerIPHistoryEntry {
  return {
    id: e.id,
    server_id: e.serverId,
    ddns_host: e.ddnsHost,
    previous_ipv4: e.previousIpv4,
    previous_ipv6: e.previousIpv6,
    current_ipv4: e.currentIpv4,
    current_ipv6: e.currentIpv6,
    ttl_seconds: e.ttlSeconds,
    observed_at: iso(e.observedAt),
    change_source: changeSourceFromProto(e.changeSource),
    operation_id: e.operationId || undefined,
  }
}

/**
 * Resolves the tracker, or null when the Server has none configured. Null rather
 * than undefined: TanStack Query rejects undefined query data.
 */
export async function getServerIPTracker(
  serverId: string
): Promise<ServerIPTracker | null> {
  try {
    const res = await call(() =>
      ipHistoryClient.getServerIPTracker({ serverId })
    )
    return res.tracker ? trackerFromProto(res.tracker) : null
  } catch (err) {
    // NotFound is the documented "not configured yet" answer, not a failure.
    if (err instanceof ApiError && err.status === 404) {
      return null
    }
    throw err
  }
}

export async function upsertServerIPTracker(input: {
  serverId: string
  ddnsHost: string
  enabled: boolean
  intervalSeconds: number
}): Promise<ServerIPTracker> {
  return call(async () => {
    const res = await ipHistoryClient.upsertServerIPTracker({
      serverId: input.serverId,
      ddnsHost: input.ddnsHost,
      enabled: input.enabled,
      intervalSeconds: input.intervalSeconds,
    })
    if (!res.tracker) throw new Error("服务端未返回追踪配置")
    return trackerFromProto(res.tracker)
  })
}

export async function deleteServerIPTracker(serverId: string): Promise<void> {
  await call(() => ipHistoryClient.deleteServerIPTracker({ serverId }))
}

export async function listServerIPHistory(input: {
  serverId: string
  pageSize?: number
  pageToken?: string
  operationId?: string
}): Promise<ServerIPHistoryPage> {
  return call(async () => {
    const res = await ipHistoryClient.listServerIPHistory({
      serverId: input.serverId,
      pageSize: input.pageSize ?? IP_HISTORY_PAGE_SIZE,
      pageToken: input.pageToken ?? "",
      operationId: input.operationId ?? "",
    })
    return {
      entries: res.entries.map(historyEntryFromProto),
      next_page_token: res.nextPageToken,
    }
  })
}

// refreshServerIP re-observes the configured DDNS host once. A failed lookup is
// a recorded observation, not an error: the response carries health=Error with
// the last valid addresses intact. Only a busy lease or a missing tracker is an
// RPC error, so callers must show tracker.ipv4_addresses/ipv6_addresses after
// either outcome.
export async function refreshServerIP(
  serverId: string
): Promise<RefreshServerIPResult> {
  return call(async () => {
    const res = await ipHistoryClient.refreshServerIP({ serverId })
    if (!res.tracker) throw new Error("服务端未返回追踪状态")
    return {
      tracker: trackerFromProto(res.tracker),
      changed: res.changed,
      history_entry: res.historyEntry
        ? historyEntryFromProto(res.historyEntry)
        : undefined,
    }
  })
}
