import AnimatedUsageLog from '../components/AnimatedUsageLog'
import { mergePendingUsage, usageRowKeys } from '../lib/pendingUsage'
import { useAutoRefresh } from '../hooks/useAutoRefresh'
import { ConversationDetails, ConversationRetentionSettings, ConversationTrigger } from '../components/ConversationDetails'
import { ImageBillingCost } from '../components/image-studio/ImageBillingCost'
import { mediaBillingUnit, type MediaBillingUnit } from '../lib/imageBilling'
import { Fragment, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'
import { createPortal } from 'react-dom'
import { CartesianGrid, Cell, Line, LineChart, Pie, PieChart, ResponsiveContainer, Tooltip as RechartsTooltip, XAxis, YAxis } from 'recharts'
import { isAstra63 } from '../lib/astra'
import { api, buildUsageLogSearchParams } from '../api'
import { getTimeRangeISO, getBucketConfig, type TimeRangeKey } from '../lib/timeRange'
import UsageInsightsDeck from '../components/usage/UsageInsightsDeck'
import UsageDateRangePopover, { formatCustomRangeChipLabel } from '../components/usage/UsageDateRangePopover'
import PageHeader from '../components/PageHeader'
import Pagination from '../components/Pagination'
import ChannelFilter, { useUsageChannel } from '../components/ChannelFilter'
import ChannelLogo from '../components/ChannelLogo'
import CompactionBadges from '../components/CompactionBadges'
import UsageDaybreakBadge from '../components/UsageDaybreakBadge'
import ModelLogo from '../components/ModelLogo'
import ReasoningEffortBadge from '../components/ReasoningEffortBadge'
import { TimingCell, TokensPerSecCell, UsageCacheBadges, UsageInputTokenCount } from '../components/UsageLogMetrics'
import Modal from '../components/Modal'
import ColumnSettingsMenu from '../components/ColumnSettingsMenu'
import UsageFilterMultiSelect from '../components/UsageFilterMultiSelect'
import StateShell from '../components/StateShell'
import { useDataLoader } from '../hooks/useDataLoader'
import { useConfirmDialog } from '../hooks/useConfirmDialog'
import { useToast } from '../hooks/useToast'
import { DEFAULT_PAGE_SIZE_OPTIONS, usePersistedPageSize } from '../hooks/usePersistedPageSize'
import type { APIKeyRow, ChartAggregation, LocalCodexRequestMetadata, LocalCodexSpeed, OpsErrorSummary, SystemSettings, UsageAPIKeyStat, UsageEndpointStat, UsageFeatureStats, UsageLog, UsageModelStat, UsageQuotaModelRate, UsageQuotaPlan, UsageStats, PromptFilterLog, PromptPolicyIncidentDetailResponse } from '../types'
import { cn, formatCompactEmail } from '../lib/utils'
import { formatUsageNumber as formatTokens } from '../lib/usageFormat'
import { buildModelShareData, formatSharePercent, type ModelShareMetric } from '../lib/usageInsights'
import './usage-insights.css'
import { formatBeijingTime } from '../utils/time'
import { Card, CardContent } from '@/components/ui/card'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from '@/components/ui/tooltip'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { Pencil, Activity, Box, CalendarDays, Clock, Zap, Sparkles, AlertTriangle, Search, Brain, DatabaseZap, X, Image as ImageIcon, Info, CircleDollarSign, BarChart3, KeyRound, Route, SlidersHorizontal, ShieldAlert, RefreshCw, ChevronDown, RotateCcw, PlugZap, FlaskConical, GripVertical, Cloud, Upload, Wrench, TrendingUp } from 'lucide-react'

import { Input } from '@/components/ui/input'
import { Select } from '@/components/ui/select'


function usageRequestedModelTitle(
  log: UsageLog,
  ultraHint: string,
  filterHint: string,
): string {
  const actual = log.effective_model?.trim()
  const parts: string[] = []
  if (log.ultra) parts.push(ultraHint)
  if (actual && actual !== log.model) parts.push(actual)
  parts.push(filterHint)
  return parts.join('\n')
}

function UsageModelLabel({ log, singleLine = false }: { log: UsageLog; singleLine?: boolean }) {
  const requested = log.model || '-'
  const effective = log.effective_model?.trim()
  return (
    <span className={cn("min-w-0 text-left", singleLine ? "truncate" : "break-all")}>
      {requested}
      {effective && effective !== requested && (
        <span className="font-semibold text-primary"> → {effective}</span>
      )}
    </span>
  )
}

// ===== 上游响应模型审计（移植自 sub2api）=====
// 变体归一化：剥掉 -latest 与日期后缀（-20250101 / -2025-01-01）后比较。
// 归一化相等 → 「疑似变体」（琥珀）；否则 → 「模型不一致」（橙）。
function normalizeModelVariant(model: string): string {
  return model
    .trim()
    .toLowerCase()
    .replace(/-latest$/, '')
    .replace(/-\d{4}-\d{2}-\d{2}$/, '')
    .replace(/-\d{8}$/, '')
}

function isLikelyModelVariant(sentModel: string, responseModel: string): boolean {
  const sent = sentModel.trim()
  const response = responseModel.trim()
  return sent !== '' && response !== '' && normalizeModelVariant(sent) === normalizeModelVariant(response)
}

function UpstreamResponseModelBadge({ log }: { log: UsageLog }) {
  const sentModel = log.image_driver_model || log.image_sent_model || log.effective_model || log.model
  const { t } = useTranslation()
  // 三态语义：mismatch 非真（未自报为 null/undefined）一律不显示。
  const responseModel = log.image_driver_model ? log.upstream_response_model : log.image_reported_model || log.upstream_response_model
  if (log.upstream_model_mismatch !== true || !responseModel) return null
  const reportLabel = t(log.image_reported_model && !log.image_driver_model ? 'usage.imageReportedModel' : 'usage.upstreamResponseModel')
  const variant = isLikelyModelVariant(sentModel, responseModel)
  const titleLines = [
    `${t('usage.requestedModel')}: ${log.model || '-'}`,
    `${t(log.image_driver_model ? 'usage.imageDriverModel' : log.image_sent_model ? 'usage.imageSentModel' : 'usage.sentUpstreamModel')}: ${sentModel || '-'}`,
    `${reportLabel}: ${responseModel}`,
  ]
  // Fast 档 + 模型不一致的组合提示：上游若同时降档（换便宜模型 + 降档），
  // 仅看 Fast 徽章或仅看 mismatch 徽章都会漏掉组合情况。
  if (isFastTier(log.billing_service_tier || log.service_tier)) {
    titleLines.push(t('usage.modelMismatchFastTierHint'))
  }
  return (
    <div
      className="w-full break-all pl-3 text-[11px]"
      title={titleLines.join('\n')}
    >
      <span className="mr-1 text-muted-foreground">↳ {reportLabel}:</span>
      <span
        className={
          variant
            ? 'font-medium text-amber-600 dark:text-amber-400'
            : 'font-medium text-orange-600 dark:text-orange-400'
        }
      >
        {responseModel}
      </span>
      <span
        className={`ml-1 inline-flex rounded px-1 py-px text-[10px] font-medium ring-1 ring-inset ${
          variant
            ? 'bg-amber-500/10 text-amber-700 ring-amber-500/30 dark:bg-amber-500/15 dark:text-amber-300 dark:ring-amber-500/30'
            : 'bg-orange-500/10 text-orange-700 ring-orange-500/30 dark:bg-orange-500/15 dark:text-orange-300 dark:ring-orange-500/30'
        }`}
      >
        {variant ? t('usage.modelVariant') : t('usage.modelMismatch')}
      </span>
    </div>
  )
}

// 网关自身发起的请求按 internal_reason 细分:测连 / 降智检测 / 超窗摘要,
// 其余未知原因统一显示为"内部请求"。
const INTERNAL_REQUEST_PRESENTATION: Record<string, { labelKey: string; tooltipKey: string; Icon: typeof Brain }> = {
  scheduled_connection_test: { labelKey: 'usage.internalScheduledActivation', tooltipKey: 'usage.internalScheduledActivationTooltip', Icon: PlugZap },
  connection_test: { labelKey: 'usage.internalConnectionTest', tooltipKey: 'usage.internalConnectionTestTooltip', Icon: PlugZap },
  intelligence_check: { labelKey: 'usage.internalIntelligenceCheck', tooltipKey: 'usage.internalIntelligenceCheckTooltip', Icon: Brain },
  quality_test: { labelKey: 'usage.internalQualityTest', tooltipKey: 'usage.internalQualityTestTooltip', Icon: FlaskConical },
  overflow_compact_summary: { labelKey: 'usage.internalOverflowSummary', tooltipKey: 'usage.internalRequestTooltip', Icon: Brain },
}

function InternalRequestBadge({ log }: { log: UsageLog }) {
  const { t } = useTranslation()
  const reason = log.internal_reason?.trim()
  if (!reason) return null

  const presentation = INTERNAL_REQUEST_PRESENTATION[reason]
  const Icon = presentation?.Icon ?? Brain
  const label = presentation ? t(presentation.labelKey) : t('usage.internalRequest')
  const parentRequestId = log.parent_request_id?.trim()
  const title = parentRequestId
    ? t('usage.internalRequestParentTooltip', { parentRequestId })
    : t(presentation?.tooltipKey ?? 'usage.internalRequestTooltip')

  return (
    <span
      className="inline-flex h-[20px] shrink-0 items-center gap-1 whitespace-nowrap rounded-md bg-fuchsia-500/[0.08] px-1.5 font-sans text-[10.5px] font-medium leading-none text-fuchsia-700 ring-1 ring-inset ring-fuchsia-500/20 dark:bg-fuchsia-500/15 dark:text-fuchsia-300"
      title={title}
    >
      <Icon className="size-2.5 shrink-0" />
      {label}
    </span>
  )
}

function getStatusBadgeClassName(statusCode: number): string {
  if (statusCode === 200) {
    return 'border-emerald-500/20 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300'
  }
  if (statusCode === 401) {
    return 'border-rose-500/20 bg-rose-500/12 text-rose-700 dark:text-rose-300'
  }
  if (statusCode === 429) {
    return 'border-amber-500/20 bg-amber-500/12 text-amber-700 dark:text-amber-300'
  }
  if (statusCode >= 500) {
    return 'border-rose-500/20 bg-rose-500/12 text-rose-700 dark:text-rose-300'
  }
  if (statusCode >= 400) {
    return 'border-amber-500/20 bg-amber-500/12 text-amber-700 dark:text-amber-300'
  }
  return 'border-slate-500/20 bg-slate-500/12 text-slate-700 dark:text-slate-300'
}

type UsagePresetRangeKey = 'today' | TimeRangeKey
const USAGE_TIME_RANGE_OPTIONS: UsagePresetRangeKey[] = ['today', '1h', '6h', '24h', '7d', '30d']
const TOOL_CALL_USAGE_TYPE = 'tool-call'
const IMAGE_GENERATION_USAGE_TYPE = 'image-generation'
const DEFAULT_USAGE_TYPES = ['stream', 'sync', 'local-report', 'compact', 'history', TOOL_CALL_USAGE_TYPE, IMAGE_GENERATION_USAGE_TYPE] as const
const USAGE_ENDPOINTS = ['/v1/chat/completions', '/v1/responses', '/v1/images/generations', '/v1/images/edits', '/v1/messages', 'codex-local'] as const
const USAGE_ERROR_KINDS = ['rate_limited_model', 'client', 'server', 'unauthorized', 'transport', 'usage_limit', 'payment_required', 'cyber_policy', 'upstream_error', 'upstream_timeout'] as const
const USAGE_TRANSPORTS = ['http', 'ws'] as const
const USAGE_BINARY_OPTIONS = ['false', 'true'] as const

function hasAllUsageOptions(values: readonly string[], options: readonly string[]) {
  return options.every((option) => values.includes(option))
}

function usageBooleanFilter(values: readonly string[]) {
  return values.length === 1 ? values[0] : undefined
}
type UsageStatusFilter = '' | '2xx' | 'error' | '4xx' | '5xx' | `${number}`

// 本页面局部的"自定义"区间标记。不污染全局 TimeRangeKey 类型 (Dashboard 等仍只识别预设档)。
type UsageTimeRangeKey = UsagePresetRangeKey | 'custom'
interface CustomRange {
  start: string // RFC3339 with offset
  end: string
}
const CUSTOM_RANGE_MAX_DAYS = 90

function dateToLocalRFC3339(date: Date): string {
  const pad = (n: number) => String(n).padStart(2, '0')
  const offset = date.getTimezoneOffset()
  const sign = offset <= 0 ? '+' : '-'
  const absOffset = Math.abs(offset)
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}${sign}${pad(Math.floor(absOffset / 60))}:${pad(absOffset % 60)}`
}

function getTodayRangeISO(): { start: string; end: string } {
  const now = new Date()
  const start = new Date(now)
  start.setHours(0, 0, 0, 0)
  return { start: dateToLocalRFC3339(start), end: dateToLocalRFC3339(now) }
}

function resolveRangeISO(
  range: UsageTimeRangeKey,
  custom: CustomRange | null,
): { start: string; end: string } {
  if (range === 'custom' && custom) {
    return { start: custom.start, end: custom.end }
  }
  if (range === 'today') {
    return getTodayRangeISO()
  }
  return getTimeRangeISO((range === 'custom' ? '24h' : range) as TimeRangeKey)
}

function getInitialUsageSearchParams(): URLSearchParams {
  if (typeof window === 'undefined') return new URLSearchParams()
  return new URLSearchParams(window.location.search)
}

function getInitialUsageAccountID(): string {
  const raw = getInitialUsageSearchParams().get('account_id') || ''
  return /^\d+$/.test(raw) ? raw : ''
}

function getInitialUsageRange(): UsageTimeRangeKey {
  const params = getInitialUsageSearchParams()
  const range = params.get('range') || ''
  if (range === 'custom' && params.get('days')) return 'custom'
  if (range === '7d' || range === '30d') return range
  return 'today'
}

function getInitialUsageCustomRange(): CustomRange | null {
  const params = getInitialUsageSearchParams()
  const days = Number(params.get('days') || 0)
  if (params.get('range') !== 'custom' || !Number.isFinite(days) || days <= 0 || days > CUSTOM_RANGE_MAX_DAYS) {
    return null
  }
  const end = new Date()
  const start = new Date(end)
  start.setDate(start.getDate() - days)
  return {
    start: dateToLocalRFC3339(start),
    end: dateToLocalRFC3339(end),
  }
}

const USAGE_ANALYSIS_VISIBILITY_KEY = 'usage_analysis_visible'
const usageStatCardContentClass = 'flex min-w-0 flex-col gap-1.5 p-3.5'
const usageStatValueClass = 'min-w-0 break-words font-sans text-[21px] font-semibold leading-tight tracking-[-0.03em] tabular-nums sm:text-[23px]'

function getInitialAnalysisVisibility(): boolean {
  try {
    return window.localStorage.getItem(USAGE_ANALYSIS_VISIBILITY_KEY) !== 'false'
  } catch {
    return true
  }
}

function persistAnalysisVisibility(visible: boolean) {
  try {
    window.localStorage.setItem(USAGE_ANALYSIS_VISIBILITY_KEY, visible ? 'true' : 'false')
  } catch {}
}

function formatAPIKeyOptionLabel(apiKey: APIKeyRow): string {
  return apiKey.name ? `${apiKey.name} · ${apiKey.key}` : apiKey.key
}

function formatUsageAPIKeyLabel(name?: string, maskedKey?: string): string {
  const trimmedName = name?.trim() ?? ''
  if (trimmedName) {
    return trimmedName
  }

  const trimmedKey = maskedKey?.trim() ?? ''
  if (!trimmedKey) {
    return ''
  }

  if (trimmedKey.length <= 8) {
    return trimmedKey
  }

  return `${trimmedKey.slice(0, 4)}...${trimmedKey.slice(-4)}`
}

// 表格里可点击进入筛选的单元格(账号/模型):悬停变主色并加下划线提示可点。
const usageClickableFilterClass = 'cursor-pointer transition-colors hover:text-primary hover:underline underline-offset-2 decoration-dotted'

function formatUsageAccountLabel(log: UsageLog): string {
  // 邮箱优先：身份账号一律显示邮箱，账号名仅作为无邮箱账号（如 relay API-key 账号）的兜底。
  // 避免 AT 导入未命名时的占位名（at-account-N 等）盖过真实邮箱身份。
  const accountEmail = log.account_email?.trim()
  if (accountEmail) {
    return formatCompactEmail(accountEmail)
  }

  const accountName = log.account_name?.trim()
  if (accountName) {
    return accountName
  }

  return log.account_id > 0 ? `ID ${log.account_id}` : '-'
}

function formatUsageAccountTitle(log: UsageLog): string {
  const accountEmail = log.account_email?.trim()
  const accountName = log.account_name?.trim()
  if (accountEmail && accountName && accountEmail !== accountName) {
    return `${accountEmail} · ${accountName}`
  }
  return accountEmail || accountName || (log.account_id > 0 ? `ID ${log.account_id}` : '-')
}

function isImageUsageLog(log: UsageLog): boolean {
  const endpoint = log.inbound_endpoint || log.endpoint || ''
  return endpoint.includes('/images/') || log.model?.startsWith('gpt-image-') || (log.image_count ?? 0) > 0
}

function formatImageBytes(bytes?: number | null): string {
  if (!bytes || bytes <= 0) return ''
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / 1024 / 1024).toFixed(2)} MB`
}

function imageResolution(log: UsageLog): string {
  if (log.image_width > 0 && log.image_height > 0) {
    return `${log.image_width}×${log.image_height}`
  }
  return log.image_size || ''
}

function safeNumber(value?: number | null): number {
  return typeof value === 'number' && Number.isFinite(value) ? value : 0
}

function formatUSD(value?: number | null, digits = 6): string {
  return `$${safeNumber(value).toFixed(digits)}`
}

function formatCostCardValue(value?: number | null): string {
  const amount = safeNumber(value)
  if (amount >= 100) {
    return `$${amount.toLocaleString(undefined, { maximumFractionDigits: 2 })}`
  }
  if (amount >= 1) {
    return `$${amount.toFixed(2)}`
  }
  if (amount >= 0.01) {
    return `$${amount.toFixed(4)}`
  }
  return `$${amount.toFixed(6)}`
}

function formatPercent(value: number, total: number): string {
  if (total <= 0) return '0.0%'
  return `${((value / total) * 100).toFixed(1)}%`
}

function formatTokenPricePerMillion(value?: number | null): string {
  return `$${safeNumber(value).toFixed(4)} / 1M Token`
}

function isFastTier(tier?: string | null): boolean {
  const normalized = (tier || '').trim().toLowerCase()
  return normalized === 'fast' || normalized === 'priority' || normalized === 'ultrafast'
}

function formatServiceTierLabel(t: ReturnType<typeof useTranslation>['t'], tier?: string | null): string {
  const normalized = (tier || '').trim().toLowerCase()
  if (!normalized) return '-'
  if (normalized === 'ultrafast') return 'Ultrafast'
  if (isFastTier(normalized)) return t('usage.billingTierFast')
  if (normalized === 'default' || normalized === 'standard') return t('usage.billingTierStandard')
  return normalized
}

function UsageCostCell({ log, usdPerPercent }: { log: UsageLog; usdPerPercent?: number }) {
  const { t, i18n } = useTranslation()
  const local = isLocalCodexReport(log)
  const quotaCost = safeNumber(local ? (log.quota_plan ? (log.quota_reference_usd || log.account_billed || log.local_api_reference?.usd) : log.local_quota_reference?.usd) : log.account_billed)
  if (quotaCost <= 0 ||
      log.status_code < 200 || log.status_code >= 300 || log.internal_reason?.trim() || log.request_state === 'running') {
    return <UsagePrice log={log} />
  }
  const percent = usdPerPercent && usdPerPercent > 0 ? quotaCost / usdPerPercent : undefined
  if (percent === undefined && (!local || log.quota_plan)) return <UsagePrice log={log} />
  const quotaLabel = percent === undefined ? t('usage.localRequestQuotaPending')
    : t('usage.requestQuotaUsed', {
      percent: percent < 0.0001 ? '<0.0001%' : `≈${new Intl.NumberFormat(i18n.language, { maximumFractionDigits: 4 }).format(percent)}%`,
    })
  return (
    <div>
      <UsagePrice log={log} />
      <div className="px-1.5 text-[11px] leading-tight tabular-nums text-muted-foreground whitespace-nowrap"
        title={local && !log.quota_plan ? t(percent === undefined ? 'usage.modelQuotaLocalCollecting' : 'usage.modelQuotaLocalNote') : undefined}>
        {quotaLabel}
      </div>
    </div>
  )
}

function UsagePrice({ log }: { log: UsageLog }) {
  const { t } = useTranslation()
  const local = isLocalCodexReport(log)
  const reference = local ? log.local_api_reference : undefined
  if (local && (!reference || safeNumber(reference.usd) <= 0)) {
    return <span className="text-muted-foreground" title={t('usage.localAPIReferenceUnavailable')}>—</span>
  }
  const tokenPrice = reference ?? log
  if (log.request_state === 'running' && (!log.progress_available || mediaBillingUnit(log.effective_model || log.model))) return <span className="text-muted-foreground" title={t('usage.pendingMetrics')}>—</span>
  const mediaUnit = mediaBillingUnit(log.effective_model || log.model)
  const mode = log.user_billing_mode || ''
  if (mode === 'per_image' || mode === 'per_video' || mode === 'per_second') return <ImageBillingCost mode={mode} media={mediaUnit !== ''} count={log.billed_image_count} unitPrice={log.image_unit_price} userBilled={log.user_billed} accountBilled={log.account_billed} />
  if (mediaUnit) return <MediaUsageCost log={log} unit={mediaUnit} />
  const accountBilled = safeNumber(log.account_billed)
  const userBilled = safeNumber(log.user_billed)
  const totalCost = safeNumber(log.total_cost)
  const displayCost = reference?.usd ?? (userBilled > 0 ? userBilled : accountBilled)
  const longContextThreshold = safeNumber(tokenPrice.long_context_threshold)
  const requestedTier = local ? log.local_request_metadata?.requested_speed : log.requested_service_tier || ''
  const astra = isAstra63(log.effective_model || log.model)
  // legacy 行（三字段拆分前）只有 service_tier 可用；新行 actual 为空表示上游未回传，
  // 不能回退到偏好请求意图的 legacy 列冒充“上游回传 Tier”。
  const actualTier = local ? log.local_request_metadata?.speed : log.actual_service_tier || (requestedTier ? '' : log.service_tier || '')
  const billingTier = reference?.speed ?? (log.billing_service_tier || log.service_tier || '')
  const hasCostContext = reference !== undefined || (log.status_code < 400 && (
    accountBilled > 0 ||
    userBilled > 0 ||
    totalCost > 0 ||
    log.input_tokens > 0 ||
    log.output_tokens > 0 ||
    log.cached_tokens > 0
  ))

  if (!hasCostContext) {
    return <span className={`${usageTableMonoClass} text-muted-foreground/50`}>-</span>
  }

  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <button
          type="button"
          className="group inline-flex cursor-help items-center gap-1 rounded-md px-1.5 py-0.5 text-left transition-colors hover:bg-muted/60 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          <span className="font-sans text-[12.5px] font-medium leading-none tracking-[-0.01em] tabular-nums text-emerald-600 antialiased dark:text-emerald-400">
            {log.request_state === 'running' && log.usage_estimated ? '≈' : ''}{formatUSD(displayCost)}
          </span>
          <Info className="size-3 shrink-0 text-muted-foreground/65 transition-colors group-hover:text-primary" />
        </button>
      </TooltipTrigger>
      <TooltipContent side="right" sideOffset={8} className="w-96 max-w-none whitespace-nowrap rounded-lg border border-slate-700 bg-slate-950 px-3 py-2.5 text-xs text-slate-50 shadow-xl">
        <div className="space-y-1.5">
          <div className="mb-1 text-xs font-semibold text-slate-300">{t('usage.costDetails')}</div>
          {tokenPrice.input_cost > 0 && (
            <CostTooltipRow label={t('usage.inputCost')} value={formatUSD(tokenPrice.input_cost)} />
          )}
          {(log.image_input_tokens ?? 0) > 0 && (
            <CostTooltipRow label={t('usage.imageInputTokens')} value={formatTokens(log.image_input_tokens ?? 0, true)} />
          )}
          {(log.image_output_tokens ?? 0) > 0 && (
            <CostTooltipRow label={t('usage.imageOutputTokens')} value={formatTokens(log.image_output_tokens ?? 0, true)} />
          )}
          {(log.cached_image_input_tokens ?? 0) > 0 && (
            <CostTooltipRow label={t('usage.cachedImageInputTokens')} value={formatTokens(log.cached_image_input_tokens ?? 0, true)} />
          )}
          {(log.image_input_cost ?? 0) > 0 && (
            <CostTooltipRow label={t('usage.imageInputCost')} value={formatUSD(log.image_input_cost ?? 0)} />
          )}
          {(log.image_cache_read_cost ?? 0) > 0 && (
            <CostTooltipRow label={t('usage.imageCacheReadCost')} value={formatUSD(log.image_cache_read_cost ?? 0)} />
          )}
          {tokenPrice.output_cost > 0 && (
            <CostTooltipRow label={t('usage.outputCost')} value={formatUSD(tokenPrice.output_cost)} />
          )}
          {log.cached_tokens > 0 && (
            <CostTooltipRow label={t('usage.cacheReadCost')} value={formatUSD(tokenPrice.cache_read_cost)} />
          )}
          {(log.cache_write_5m_tokens ?? 0) > 0 && (
            <CostTooltipRow label={t(astra ? 'usage.cacheWrite30mCost' : 'usage.cacheWrite5mCost')} value={formatUSD(log.cache_write_5m_cost)} />
          )}
          {(log.cache_write_1h_tokens ?? 0) > 0 && (
            <CostTooltipRow label={t(astra ? 'usage.cacheWrite12hCost' : 'usage.cacheWrite1hCost')} value={formatUSD(log.cache_write_1h_cost)} />
          )}
          {log.input_tokens > 0 && (
            <CostTooltipRow label={t('usage.inputUnitPrice')} value={formatTokenPricePerMillion(tokenPrice.input_price_per_mtoken)} valueClassName="text-sky-300" />
          )}
          {log.output_tokens > 0 && (
            <CostTooltipRow label={t('usage.outputUnitPrice')} value={formatTokenPricePerMillion(tokenPrice.output_price_per_mtoken)} valueClassName="text-violet-300" />
          )}
          {log.cached_tokens > 0 && tokenPrice.cache_read_price_per_mtoken > 0 && (
            <CostTooltipRow label={t('usage.cacheReadUnitPrice')} value={formatTokenPricePerMillion(tokenPrice.cache_read_price_per_mtoken)} valueClassName="text-cyan-300" />
          )}
          {(log.cache_write_5m_tokens ?? 0) > 0 && (log.cache_write_5m_price_per_mtoken ?? 0) > 0 && (
            <CostTooltipRow label={t(astra ? 'usage.cacheWrite30mUnitPrice' : 'usage.cacheWrite5mUnitPrice')} value={formatTokenPricePerMillion(log.cache_write_5m_price_per_mtoken)} valueClassName="text-amber-300" />
          )}
          {(log.cache_write_1h_tokens ?? 0) > 0 && (log.cache_write_1h_price_per_mtoken ?? 0) > 0 && (
            <CostTooltipRow label={t(astra ? 'usage.cacheWrite12hUnitPrice' : 'usage.cacheWrite1hUnitPrice')} value={formatTokenPricePerMillion(log.cache_write_1h_price_per_mtoken)} valueClassName="text-amber-300" />
          )}
          {requestedTier && (
            <CostTooltipRow label={t('usage.requestedTier')} value={formatServiceTierLabel(t, requestedTier)} valueClassName="text-slate-200" />
          )}
          {actualTier && (
            <CostTooltipRow
              label={t('usage.actualTier')}
              value={formatServiceTierLabel(t, actualTier)}
              valueClassName={isFastTier(actualTier) ? 'text-amber-300' : 'text-slate-200'}
            />
          )}
          <CostTooltipRow
            label={t('usage.billingTier')}
            value={formatServiceTierLabel(t, billingTier)}
            valueClassName={isFastTier(billingTier) ? 'text-amber-300' : 'text-slate-200'}
          />
          {reference?.cache_write_surcharge_excluded && (
            <div className="text-slate-300">{t('usage.localAPIReferenceCache')}</div>
          )}
          {tokenPrice.long_context && longContextThreshold > 0 && (
            <CostTooltipRow
              label={t('usage.billingContext')}
              value={t('usage.billingContextLong', {
                input: formatTokens(log.input_tokens, true),
                threshold: formatTokens(longContextThreshold, true),
              })}
              valueClassName="text-orange-300"
            />
          )}
        </div>
      </TooltipContent>
    </Tooltip>
  )
}

// MediaUsageCost 是 Grok Imagine 媒体行(用户按上游成本计费)的价格列:展示计费单位
// (张数 / 视频秒数)与上游成本;视频提交行在完成时才结算,成功但无单价的行标"未定价"。
function MediaUsageCost({ log, unit }: { log: UsageLog; unit: MediaBillingUnit }) {
  const { t } = useTranslation()
  const accountBilled = safeNumber(log.account_billed)
  const userBilled = safeNumber(log.user_billed)
  const units = unit === 'second' ? safeNumber(log.video_seconds) : safeNumber(log.image_count)
  if (log.status_code >= 400) {
    return <span className={`${usageTableMonoClass} text-muted-foreground/50`}>-</span>
  }
  if (unit === 'second' && units <= 0) {
    return <span className="text-[11px] text-muted-foreground">{t('usage.videoSettlesOnDone')}</span>
  }
  if (units > 0 && accountBilled <= 0) {
    return <span className="inline-flex items-center gap-1 text-[11px] font-medium text-amber-600 dark:text-amber-400" title={t('usage.mediaUnpricedHint')}><AlertTriangle className="size-3.5" />{t('settings.pricing.mediaBilling.unpriced')}</span>
  }
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <button type="button" className="group inline-flex cursor-help items-center gap-1 rounded-md px-1.5 py-0.5 text-left transition-colors hover:bg-muted/60 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">
          <span className="font-sans text-[12.5px] font-medium leading-none tracking-[-0.01em] tabular-nums text-emerald-600 antialiased dark:text-emerald-400">{formatUSD(userBilled > 0 ? userBilled : accountBilled)}</span>
          <Info className="size-3 shrink-0 text-muted-foreground/65 transition-colors group-hover:text-primary" />
        </button>
      </TooltipTrigger>
      <TooltipContent side="right" sideOffset={8} className="w-72 max-w-none whitespace-nowrap rounded-lg border border-slate-700 bg-slate-950 px-3 py-2.5 text-xs text-slate-50 shadow-xl">
        <div className="space-y-1.5">
          <div className="mb-1 text-xs font-semibold text-slate-300">{t('usage.costDetails')}</div>
          <CostTooltipRow label={t('usage.mediaBillingBasis')} value={t(unit === 'second' ? 'usage.mediaUnitsVideo' : 'usage.mediaUnitsImage', { count: units })} />
          <CostTooltipRow label={t('usage.mediaUpstreamCostLabel')} value={formatUSD(accountBilled)} />
          {units > 0 && <CostTooltipRow label={t('settings.pricing.mediaBilling.upstreamCost')} value={`${formatUSD(accountBilled / units)}${t(unit === 'second' ? 'settings.pricing.perSecondUnit' : 'settings.pricing.perImageUnit')}`} valueClassName="text-sky-300" />}
        </div>
      </TooltipContent>
    </Tooltip>
  )
}

function CostTooltipRow({ label, value, valueClassName = 'font-medium text-white' }: { label: string; value: string; valueClassName?: string }) {
  return (
    <div className="flex items-center justify-between gap-6">
      <span className="text-slate-400">{label}</span>
      <span className={`font-geist-mono tabular-nums ${valueClassName}`}>{value}</span>
    </div>
  )
}

const modelMetricLabels = {
  amount: 'usage.modelPieAmount',
  requests: 'usage.modelPieRequests',
  quota: 'usage.modelPieQuota',
} as const

function quotaPlanKey(quota: UsageQuotaPlan): string {
  return JSON.stringify([quota.source ?? '', quota.plan, quota.pool_id ?? ''])
}

function quotaPlanLabel(t: ReturnType<typeof useTranslation>['t'], quota: UsageQuotaPlan): string {
  const plan = quota.plan.charAt(0).toUpperCase() + quota.plan.slice(1)
  if (quota.source === 'codex-local') {
    return [plan, t('usage.localCodexReport'), quota.pool_id?.slice(0, 8)].filter(Boolean).join(' · ')
  }
  return [plan, t('usage.modelQuotaGateway')].join(' · ')
}

function quotaSpeedName(speed: string, standard: string) {
  return speed === 'standard' ? standard : speed.charAt(0).toUpperCase() + speed.slice(1)
}

function QuotaRateTrendPanel({ plans }: { plans: UsageQuotaPlan[] }) {
  const { t, i18n } = useTranslation()
  const [selectedPlan, setSelectedPlan] = useState('')
  const plan = plans.find((item) => item.plan === selectedPlan) ?? plans.find((item) => item.daily_rates?.length) ?? plans[0]
  const rates = plan.daily_rates ?? []
  const latest = rates[rates.length - 1]
  const series = new Map<string, { key: string; name: string; color: string; latest: number }>()
  const standard = t('usage.modelQuotaSpeedStandard')
  const pointsByDay = new Map(rates.map((point) => {
    const values: Record<string, number> = {}
    for (const rate of point.model_rates ?? []) {
      if (!(rate.usd_per_percent > 0)) continue
      const id = JSON.stringify([rate.model, rate.speed])
      const index = series.size
      const line = series.get(id) ?? {
        key: `rate${index}`,
        name: `${rate.model} · ${quotaSpeedName(rate.speed, standard)}`,
        color: modelPieColors[index] ?? `hsl(${(index * 137) % 360} 65% 50%)`,
        latest: 0,
      }
      line.latest = values[line.key] = rate.usd_per_percent
      series.set(id, line)
    }
    return [point.date, { date: point.date, usd_per_percent: point.usd_per_percent, ...values }] as const
  }))
  const lines = Array.from(series.values())
  if (!lines.length && latest) {
    lines.push({ key: 'usd_per_percent', name: t('usage.modelQuotaBlended'), color: modelPieColors[0], latest: latest.usd_per_percent })
  }
  const chartData = []
  if (latest) {
    const day = new Date(rates[0].date)
    const lastDay = new Date(latest.date)
    while (day <= lastDay) {
      const date = day.toISOString().slice(0, 10)
      chartData.push(pointsByDay.get(date) ?? { date, usd_per_percent: null, samples: 0 })
      day.setUTCDate(day.getUTCDate() + 1)
    }
  }
  const money = new Intl.NumberFormat(i18n.language, { style: 'currency', currency: 'USD', maximumSignificantDigits: 5 })
  const shortDate = new Intl.DateTimeFormat(i18n.language, { month: 'numeric', day: 'numeric', timeZone: 'UTC' })
  const title = t('usage.quotaRateTrendTitle')

  return (
    <PanelShell className="col-span-full">
      <PanelHeader
        accent="blue"
        icon={<TrendingUp />}
        title={title}
        description={t('usage.quotaRateTrendDesc')}
        trailing={plans.length > 1 ? (
          <Select compact className="w-36"
            aria-label={t('usage.modelQuotaPlan')}
            value={plan.plan}
            onValueChange={setSelectedPlan}
            options={plans.map((item) => ({ label: quotaPlanLabel(t, item), value: item.plan }))}
          />
        ) : <strong className="text-sm">{quotaPlanLabel(t, plan)}</strong>}
      />
      <div className="min-h-[18rem] sm:min-h-[17rem]">
        {latest ? <>
          <div className="mb-3 flex flex-wrap gap-x-5 gap-y-2 text-xs">
            {lines.map((line) => (
              <span key={line.key} className="inline-flex items-center gap-1.5">
                <span className="usage-model-dot" style={{ background: line.color }} />
                {line.name}
                <strong className="tabular-nums">{money.format(line.latest)}</strong>
              </span>
            ))}
          </div>
          <ResponsiveContainer width="100%" height={200}>
            <LineChart data={chartData} title={title} margin={{ top: 8, right: 18, bottom: 0, left: 0 }}>
              <CartesianGrid vertical={false} stroke="var(--color-border)" strokeDasharray="3 3" />
              <XAxis dataKey="date" tickFormatter={(date) => shortDate.format(new Date(date))}
                tick={{ fill: 'var(--color-muted-foreground)', fontSize: 11 }} tickLine={false} axisLine={false}
                minTickGap={12} padding={{ left: 12, right: 12 }} />
              <YAxis width={70} tickFormatter={money.format}
                tick={{ fill: 'var(--color-muted-foreground)', fontSize: 11 }} tickLine={false} axisLine={false}
                domain={[(min: number) => min * 0.95, (max: number) => max * 1.05]} />
              <RechartsTooltip
                formatter={(value, name) => [money.format(Number(value)), name]}
                contentStyle={{ backgroundColor: 'var(--color-card)', border: '1px solid var(--color-border)', borderRadius: 12, fontSize: 12 }}
              />
              {lines.map((line) => (
                <Line key={line.key} type="linear" dataKey={line.key} name={line.name} stroke={line.color}
                  strokeWidth={2} dot={{ r: 3 }} connectNulls isAnimationActive={false} />
              ))}
            </LineChart>
          </ResponsiveContainer>
        </> : <EmptyPanel accent="blue" icon={<TrendingUp />} text={t('usage.quotaRateTrendEmpty')} />}
      </div>
    </PanelShell>
  )
}

function QuotaModelRates({ rates = [], onRateSaved }: { rates?: UsageQuotaModelRate[]; onRateSaved: () => Promise<unknown> }) {
  const { t } = useTranslation()
  const { showToast } = useToast()
  const [draft, setDraft] = useState<{ row: UsageQuotaModelRate; value: string } | null>(null)
  const [saving, setSaving] = useState(false)
  const speedName = (speed: string) => quotaSpeedName(speed, t('usage.modelQuotaSpeedStandard'))
  const save = async (value: number | null) => {
    if (!draft || saving || (value !== null && (!Number.isFinite(value) || value <= 0))) return
    setSaving(true)
    try {
      await api.setQuotaRate(draft.row.model, draft.row.speed, value)
      setDraft(null)
      showToast(t('usage.quotaRateSaved'), 'success')
      await onRateSaved()
    } catch (error) {
      showToast(error instanceof Error ? error.message : t('common.error'), 'error')
    } finally {
      setSaving(false)
    }
  }

  return (
    <section className="usage-quota-model-rates">
      <h4>{t('usage.modelQuotaRates')}</h4>
      <p>{t('usage.modelQuotaRatesNote')}</p>
      <div className="usage-quota-model-rates-scroll">
        {rates.length > 0 ? (
          <table aria-label={t('usage.modelQuotaRates')}>
            <thead>
              <tr>
                <th scope="col">{t('usage.tableModel')}</th>
                <th scope="col">{t('usage.modelQuotaSpeed')}</th>
                <th scope="col">{t('usage.modelQuotaRateColumn')}</th>
              </tr>
            </thead>
            <tbody>
              {rates.map((rate) => (
                <tr key={`${rate.model}:${rate.speed}`}>
                  <th scope="row">{rate.model}</th>
                  <td>{speedName(rate.speed)}</td>
                  <td title={t('usage.modelQuotaSamples', { count: rate.samples })}>
                    {rate.manual ? <span className="text-primary">{t('usage.quotaManual')} </span>
                      : rate.provisional ? <span className="text-muted-foreground">{t('usage.modelQuotaPreliminary')} </span>
                      : rate.samples === 0 && <span className="text-muted-foreground">{t('usage.modelQuotaBlended')} </span>}
                    <button type="button" className="inline-flex items-center gap-1 text-primary hover:underline" disabled={saving}
                      aria-label={`${t('usage.editQuotaRate')} · ${rate.model} · ${speedName(rate.speed)}`}
                      onClick={() => setDraft({ row: rate, value: String(rate.usd_per_percent) })}>
                      {formatCostCardValue(rate.usd_per_percent)} <Pencil size={12} />
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        ) : <p>{t('usage.modelQuotaRatesPending')}</p>}
      </div>
      {draft && (
        <form className="mt-3 flex flex-wrap items-end gap-2" onSubmit={(event) => {
          event.preventDefault()
          void save(Number(draft.value))
        }}>
          <label className="grid gap-1">
            {draft.row.model} · {speedName(draft.row.speed)} · {t('usage.quotaSeedLabel')}
            <Input key={draft.row.model + draft.row.speed} autoFocus className="w-44" type="number" min="0" step="any"
              required disabled={saving} value={draft.value} onChange={(event) => setDraft({ ...draft, value: event.target.value })} />
          </label>
          <Button size="sm" type="submit" disabled={saving || !(Number(draft.value) > 0)}>{t('common.save')}</Button>
          <Button size="sm" type="button" variant="outline" disabled={saving} onClick={() => setDraft(null)}>{t('common.cancel')}</Button>
          {draft.row.manual && <Button size="sm" type="button" variant="ghost" disabled={saving} onClick={() => void save(null)}>
            {t('usage.quotaAuto')}
          </Button>}
        </form>
      )}
    </section>
  )
}

function ModelStatsPanel({ stats, quotaPlans = [], showFullUsageNumbers, onRateSaved }: {
  onRateSaved: () => Promise<unknown>
  quotaPlans?: UsageQuotaPlan[]
  stats: UsageModelStat[]
  showFullUsageNumbers: boolean
}) {
  const { t, i18n } = useTranslation()
  const [selectedMetric, setSelectedMetric] = useState<ModelShareMetric | null>(null)
  const [selectedPlan, setSelectedPlan] = useState('')
  const rankingRef = useRef<HTMLDivElement>(null)
  const plan = quotaPlans.find((item) => quotaPlanKey(item) === selectedPlan) ?? quotaPlans[0]
  const cycleStart = plan?.cycle_start
  const cycleEnd = plan?.cycle_end
  const cycleModels = cycleStart && cycleEnd ? plan.models : undefined
  const hasAmount = stats.some((item) => safeNumber(item.user_billed) > 0)
  const fallbackMetric = hasAmount ? 'amount' : 'requests'
  const defaultMetric = plan ? 'quota' : fallbackMetric
  const metric = selectedMetric === 'quota' && !plan ? fallbackMetric : selectedMetric ?? defaultMetric
  const isQuota = metric === 'quota'
  const unattributed = isQuota ? safeNumber(plan?.unattributed_quota_percent) : 0
  const { items, total } = buildModelShareData(
    isQuota ? plan?.models ?? [] : stats, metric, t('usage.modelStatsOther'),
    unattributed > 0 ? { label: t('usage.modelQuotaUnattributed'), value: unattributed } : undefined,
  )
  const metricLabel = t(modelMetricLabels[metric])
  const localQuota = plan?.source === 'codex-local'
  const adaptive = plan?.adaptive
  const chartLabel = isQuota
    ? t(cycleModels ? 'usage.modelQuotaCycleWindow' : localQuota ? 'usage.modelQuotaLocalWindow' : 'usage.modelQuotaWindow')
    : metricLabel
  const percentFormat = new Intl.NumberFormat(i18n.language, { maximumFractionDigits: 2, style: 'percent' })
  const quotaPercentFormat = new Intl.NumberFormat(i18n.language, {
    style: 'percent',
    minimumFractionDigits: 2,
    maximumFractionDigits: 2,
  })
  const formatMetricValue = (value: number) => {
    if (isQuota) {
      return value > 0 && value < 0.01 ? '<0.01%' : `≈${quotaPercentFormat.format(value / 100)}`
    }
    return metric === 'amount' ? formatCostCardValue(value) : formatTokens(value, showFullUsageNumbers)
  }
  const centerValue = formatMetricValue(total)
  const chartValue = !isQuota && centerValue.length > 10
    ? `${metric === 'amount' ? '$' : ''}${formatTokens(total, false)}`
    : centerValue
  const metrics: ModelShareMetric[] = plan ? ['quota', 'amount', 'requests'] : ['amount', 'requests']

  return (
    <PanelShell className="usage-model-panel">
      <PanelHeader
        accent="blue"
        icon={<BarChart3 />}
        title={t('usage.modelStatsTitle')}
        description={t('usage.modelStatsDesc')}
        trailing={stats.length > 0 || plan ? (
          <div className="usage-metric-toggle" role="group" aria-label={t('usage.modelPieTitle')}>
            {metrics.map((value) => (
              <button key={value} type="button" aria-pressed={metric === value} onClick={() => {
                setSelectedMetric(value)
                if (rankingRef.current) rankingRef.current.scrollTop = 0
              }}>
                {t(modelMetricLabels[value])}
              </button>
            ))}
          </div>
        ) : undefined}
      />
      {isQuota && plan && (
        <div className="usage-quota-summary">
          {quotaPlans.length > 1 ? (
            <Select compact className="min-w-28"
              aria-label={t('usage.modelQuotaPlan')}
              value={quotaPlanKey(plan)}
              onValueChange={setSelectedPlan}
              options={quotaPlans.map((item) => ({ label: quotaPlanLabel(t, item), value: quotaPlanKey(item) }))}
            />
          ) : <strong>{quotaPlanLabel(t, plan)}</strong>}
          {adaptive ? (
            <>
              <span title={t('usage.modelQuotaObservedResetsAt', { time: formatBeijingTime(adaptive.resets_at) })}>
                {t('usage.modelQuotaAdaptiveObserved', {
                  percent: percentFormat.format(adaptive.observed_percent / 100),
                  time: formatBeijingTime(adaptive.observed_at),
                })}
              </span>
            </>
          ) : (
            <>
              {plan.usd_per_percent !== undefined && (
                <span>{t(localQuota ? 'usage.modelQuotaLocalRate' : 'usage.modelQuotaRate', { amount: formatCostCardValue(plan.usd_per_percent) })}</span>
              )}
              <span>{t('usage.modelQuotaSamples', { count: plan.samples })}</span>
            </>
          )}
          {localQuota && (
            <>
              <span>{t('usage.modelQuotaLocalNote')}</span>
              {typeof plan.observed_used_percent === 'number' && (
                <span title={[
                  plan.observed_at ? t('usage.modelQuotaObservedAt', { time: formatBeijingTime(plan.observed_at) }) : null,
                  plan.observed_resets_at ? t('usage.modelQuotaObservedResetsAt', { time: formatBeijingTime(plan.observed_resets_at) }) : null,
                ].filter(Boolean).join(' · ') || undefined}>
                  {t('usage.modelQuotaObservedPercent', { percent: percentFormat.format(plan.observed_used_percent / 100) })}
                </span>
              )}
            </>
          )}
        </div>
      )}
      {isQuota && cycleStart && cycleEnd && (
        <p className="mb-3 text-xs text-muted-foreground">{t('usage.modelQuotaCycleRange', {
          start: formatBeijingTime(cycleStart),
          end: formatBeijingTime(cycleEnd),
        })}</p>
      )}
      {items.length === 0 ? (
        <EmptyPanel accent="blue" icon={<BarChart3 />}
          text={t(isQuota && !plan?.usd_per_percent
            ? localQuota ? 'usage.modelQuotaLocalCollecting' : 'usage.modelQuotaCollecting'
            : 'usage.noModelStats')}
        />
      ) : (
        <>
          <div className="usage-model-layout">
            <figure className="usage-model-figure">
              <div className="usage-model-chart" title={centerValue} role="img" aria-label={`${t('usage.modelPieTitle')} · ${chartLabel} · ${centerValue}`}>
                {total > 0 ? (
                  <ResponsiveContainer width="100%" height="100%">
                    <PieChart accessibilityLayer={false}>
                      <Pie data={items} dataKey="value" nameKey="model" cx="50%" cy="50%" innerRadius="74%" outerRadius="94%" strokeWidth={0} isAnimationActive={false}>
                        {items.map((item, index) => <Cell key={item.key} fill={modelPieColors[index % modelPieColors.length]} />)}
                      </Pie>
                      <RechartsTooltip
                        cursor={false}
                        formatter={(value, name) => [formatMetricValue(Number(value ?? 0)), String(name ?? '')]}
                        contentStyle={{ backgroundColor: 'var(--color-card)', border: '1px solid var(--color-border)', borderRadius: 12, fontSize: 12 }}
                        itemStyle={{ color: 'var(--color-foreground)' }}
                      />
                    </PieChart>
                  </ResponsiveContainer>
                ) : <div className="usage-model-chart-empty" />}
                <div className="usage-model-chart-center">
                  <span className="usage-eyebrow">{t(unattributed > 0 ? 'usage.modelQuotaReconciledTotal' : 'usage.modelSubtotal')}</span>
                  <strong>{chartValue}</strong>
                  <span>{chartLabel}</span>
                </div>
              </div>
            </figure>
            <div ref={rankingRef} className="usage-model-ranking" tabIndex={0} role="region" aria-label={t('usage.modelStatsTitle')}>
              <div className="usage-ranking-heading">
                <span>{t('usage.tableModel')}</span>
                <span>{isQuota ? chartLabel : `${metricLabel} · %`}</span>
              </div>
              {items.map((item, index) => (
                <div key={item.key} className="usage-model-row">
                  <div className="usage-model-row-main">
                    <div className="usage-model-name">
                      <span className="usage-model-dot" aria-hidden="true" style={{ background: modelPieColors[index % modelPieColors.length] }} />
                      {!item.isOther && item.key !== 'aggregate:unattributed' && <ModelLogo model={item.model} size={20} className="shrink-0" />}
                      <span title={item.model}>{item.model}</span>
                    </div>
                    <div className="usage-model-value">
                      <strong>{formatMetricValue(item.value)}</strong>
                      {!isQuota && <span>{formatSharePercent(item.share)}</span>}
                    </div>
                  </div>
                  {item.key !== 'aggregate:unattributed' && (
                    <div className="usage-row-meta">
                      <span>{t('usage.modelStatsRequests')} <b>{formatTokens(item.requests, showFullUsageNumbers)}</b></span>
                      <span>{t('usage.modelStatsTokens')} <b title={formatTokens(item.tokens, true)}>{formatTokens(item.tokens, showFullUsageNumbers)}</b></span>
                      {item.errors > 0 && <span className="text-amber-600 dark:text-amber-400">{t('usage.modelStatsErrors')} {formatTokens(item.errors, showFullUsageNumbers)}</span>}
                    </div>
                  )}
                  <div className="usage-share-track" aria-hidden="true">
                    <div style={{ width: `${item.share}%`, background: modelPieColors[index % modelPieColors.length] }} />
                  </div>
                </div>
              ))}
            </div>
          </div>
          {!isQuota && (
            <div className="usage-panel-footer usage-model-note">
              <Info aria-hidden="true" />
              <span>{t('usage.modelStatsScope')}</span>
            </div>
          )}
        </>
      )}
      {isQuota && adaptive?.rate_editable && <QuotaModelRates rates={adaptive.model_rates} onRateSaved={onRateSaved} />}
    </PanelShell>
  )
}

function FeatureStatsPanel({ stats, totalRequests, showFullUsageNumbers }: {
  stats?: UsageFeatureStats
  totalRequests: number
  showFullUsageNumbers: boolean
}) {
  const { t } = useTranslation()
  const stream = Math.max(0, safeNumber(stats?.stream_requests))
  const sync = Math.max(0, safeNumber(stats?.sync_requests))
  const share = (value: number) => totalRequests > 0 ? Math.max(0, Math.min(100, value / totalRequests * 100)) : 0
  const features = [
    { key: 'featureCache', value: stats?.cache_hit_requests, icon: <DatabaseZap />, accent: 'cyan' },
    { key: 'featureReasoning', value: stats?.reasoning_requests, icon: <Brain />, accent: 'violet' },
    { key: 'featureFast', value: stats?.fast_requests, icon: <Zap />, accent: 'blue' },
    { key: 'featureImage', value: stats?.image_requests, icon: <ImageIcon />, accent: 'amber' },
  ] as const

  return (
    <PanelShell className="usage-feature-panel">
      <PanelHeader accent="cyan" icon={<Activity />} title={t('usage.featureStatsTitle')} description={t('usage.featureStatsDesc')} />
      <div className="usage-transport">
        <div className="usage-transport-values">
          {[{ key: 'featureStream', value: stream }, { key: 'featureSync', value: sync }].map((item) => (
            <div key={item.key}>
              <span className="usage-transport-label"><i aria-hidden="true" />{t(`usage.${item.key}`)}</span>
              <div><strong>{formatTokens(item.value, showFullUsageNumbers)}</strong><span>{formatSharePercent(share(item.value))}</span></div>
            </div>
          ))}
        </div>
        <div className="usage-transport-track" aria-hidden="true">
          <span style={{ width: `${share(stream)}%` }} />
          <span style={{ width: `${share(sync)}%` }} />
        </div>
      </div>
      <div className="usage-feature-heading"><span className="usage-eyebrow">{t('usage.featureTraits')}</span><span>{t('usage.featureOverlapHint')}</span></div>
      <div className="usage-feature-grid">
        {features.map((item) => {
          const value = Math.max(0, safeNumber(item.value))
          return (
            <div key={item.key} className="usage-feature-item">
              <span aria-hidden="true" className={cn('usage-feature-icon', PANEL_ACCENTS[item.accent].chip)}>{item.icon}</span>
              <div className="usage-feature-content">
                <span>{t(`usage.${item.key}`)}</span>
                <div><strong>{formatTokens(value, showFullUsageNumbers)}</strong><span>{formatSharePercent(share(value))}</span></div>
              </div>
            </div>
          )
        })}
      </div>
      <div className="usage-panel-footer usage-status-strip">
        {[{ key: 'featureRetry', value: stats?.retry_requests, icon: <RefreshCw />, tone: 'text-amber-600 dark:text-amber-400' }, { key: 'featureError', value: stats?.error_requests, icon: <AlertTriangle />, tone: 'text-rose-600 dark:text-rose-400' }].map((item) => {
          const value = Math.max(0, safeNumber(item.value))
          return (
            <div key={item.key} className={value > 0 ? item.tone : undefined}>
              <span className="usage-status-label"><span aria-hidden="true">{item.icon}</span>{t(`usage.${item.key}`)}</span>
              <strong>{formatTokens(value, showFullUsageNumbers)}</strong><span>{formatSharePercent(share(value))}</span>
            </div>
          )
        })}
      </div>
    </PanelShell>
  )
}

function EndpointStatsPanel({
  stats,
  totalRequests,
  showFullUsageNumbers,
}: {
  stats: UsageEndpointStat[]
  totalRequests: number
  showFullUsageNumbers: boolean
}) {
  const { t } = useTranslation()
  return (
    <DistributionPanel
      accent="violet"
      title={t('usage.endpointStatsTitle')}
      description={t('usage.endpointStatsDesc')}
      emptyText={t('usage.noEndpointStats')}
      icon={<Route />}
      items={stats.map((item) => ({
        key: item.endpoint,
        label: item.endpoint,
        // 端点是 URL 路径，用等宽字体更清晰
        mono: true,
        requests: item.requests,
        tokens: item.tokens,
        errors: item.error_count,
      }))}
      totalRequests={totalRequests}
      showFullUsageNumbers={showFullUsageNumbers}
    />
  )
}

function APIKeyStatsPanel({
  stats,
  totalRequests,
  showFullUsageNumbers,
}: {
  stats: UsageAPIKeyStat[]
  totalRequests: number
  showFullUsageNumbers: boolean
}) {
  const { t } = useTranslation()
  return (
    <DistributionPanel
      accent="amber"
      title={t('usage.apiKeyStatsTitle')}
      description={t('usage.apiKeyStatsDesc')}
      emptyText={t('usage.noApiKeyStats')}
      icon={<KeyRound />}
      items={stats.map((item) => ({
        key: `${item.api_key_id}-${item.label}`,
        label: item.label,
        requests: item.requests,
        tokens: item.tokens,
        errors: item.error_count,
      }))}
      limit={3}
      totalRequests={totalRequests}
      showFullUsageNumbers={showFullUsageNumbers}
    />
  )
}

function DistributionPanel({
  accent,
  title,
  description,
  emptyText,
  icon,
  items,
  limit = 6,
  totalRequests,
  showFullUsageNumbers,
}: {
  accent: PanelAccentKey
  title: string
  description: string
  emptyText: string
  icon: ReactNode
  items: Array<{ key: string; label: string; mono?: boolean; requests: number; tokens: number; errors: number }>
  limit?: number
  totalRequests: number
  showFullUsageNumbers: boolean
}) {
  const { t } = useTranslation()
  const visibleItems = items.slice(0, limit)

  return (
    <PanelShell>
      <PanelHeader accent={accent} icon={icon} title={title} description={description} trailing={<span className="usage-panel-badge">{t('usage.requestShare')}</span>} />

      {visibleItems.length === 0 ? (
        <EmptyPanel accent={accent} icon={icon} text={emptyText} />
      ) : (
        <div className="usage-distribution-list">
          {visibleItems.map((item, index) => (
            <div key={item.key} className="usage-distribution-row">
              <div className="flex items-start justify-between gap-3">
                <div className="flex min-w-0 items-start gap-2.5">
                  <RankBadge accent={accent} rank={index + 1} />
                  <div className="min-w-0">
                    <div
                      className={cn(
                        "truncate text-sm font-semibold leading-tight tracking-tight text-foreground",
                        // 端点是路径（代码性质）保留等宽；密钥名等宽显糙，用常规字体
                        item.mono && "font-geist-mono text-[13px]",
                      )}
                      title={item.label}
                    >
                      {item.label}
                    </div>
                    <div className="mt-0.5 flex flex-wrap items-center gap-x-2.5 gap-y-0.5 text-[11px] text-muted-foreground">
                      <span className="tabular-nums">{t('usage.modelStatsRequests')} {formatTokens(item.requests, showFullUsageNumbers)}</span>
                      <span aria-hidden="true" className="text-border">·</span>
                      <span className="tabular-nums">{t('usage.modelStatsTokens')} {formatTokens(item.tokens, showFullUsageNumbers)}</span>
                      {item.errors > 0 && (
                        <>
                          <span aria-hidden="true" className="text-border">·</span>
                          <span className="tabular-nums text-amber-600 dark:text-amber-400">{t('usage.modelStatsErrors')} {formatTokens(item.errors, showFullUsageNumbers)}</span>
                        </>
                      )}
                    </div>
                  </div>
                </div>
                <span className="ml-1 inline-block min-w-[3.25rem] shrink-0 text-right font-geist-mono text-[13px] font-semibold tabular-nums tracking-tight text-foreground">
                  {formatSharePercent(totalRequests > 0 ? safeNumber(item.requests) / totalRequests * 100 : 0)}
                </span>
              </div>
              <div className="pl-[30px]">
                <AccentBar accent={accent} ratio={totalRequests > 0 ? safeNumber(item.requests) / totalRequests : 0} />
              </div>
            </div>
          ))}
        </div>
      )}
    </PanelShell>
  )
}

function ImageUsageBadge({ log }: { log: UsageLog }) {
  const { t } = useTranslation()
  const rows = [
    { label: t('usage.requestedModel'), value: log.image_sent_model ? log.model : '' },
    { label: t('usage.imageSentModel'), value: log.image_sent_model },
    { label: t('usage.imageReportedModel'), value: log.image_reported_model || (log.image_sent_model ? t('usage.imageModelUnreported') : '') },
    { label: t('usage.imageDriverModel'), value: log.image_driver_model },
    { label: t('usage.upstreamResponseModel'), value: log.image_sent_model ? log.upstream_response_model : '' },
    { label: t('usage.imageTooltipCount'), value: log.image_count > 0 ? String(log.image_count) : '' },
    { label: t('usage.imageTooltipResolution'), value: imageResolution(log) },
    { label: t('usage.imageTooltipBytes'), value: formatImageBytes(log.image_bytes) },
    { label: t('usage.imageTooltipFormat'), value: log.image_format?.toUpperCase() || '' },
    { label: t('usage.imageTooltipRequestSize'), value: log.image_size || '' },
  ].filter((row) => row.value)
  const title = rows.length > 0
    ? rows.map((row) => `${row.label}: ${row.value}`).join('\n')
    : t('usage.imageTooltipNoDetails')

  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span
          aria-label={title}
          tabIndex={0}
          className="inline-flex w-fit shrink-0 cursor-help items-center justify-center gap-0.5 rounded-full border border-transparent bg-cyan-500/12 px-2 py-0.5 text-[11px] font-semibold whitespace-nowrap text-cyan-700 transition-colors dark:bg-cyan-500/20 dark:text-cyan-300 [&>svg]:pointer-events-none [&>svg]:size-3"
        >
          <ImageIcon className="size-3" />
          {t('usage.imageRequest')}
        </span>
      </TooltipTrigger>
      <TooltipContent side="top" sideOffset={6} className="max-w-64 p-2.5">
        <div className="space-y-1.5">
          <div className="font-semibold">{t('usage.imageTooltipTitle')}</div>
          {rows.length > 0 ? rows.map((row) => (
            <div key={row.label} className="flex min-w-44 items-center justify-between gap-4">
              <span className="text-background/70">{row.label}</span>
              <span className="min-w-0 break-all text-right font-geist-mono tabular-nums">{row.value}</span>
            </div>
          )) : (
            <div className="text-background/70">{t('usage.imageTooltipNoDetails')}</div>
          )}
        </div>
      </TooltipContent>
    </Tooltip>
  )
}

function StatusCodeBadge({ log }: { log: UsageLog }) {
  const { t } = useTranslation()
  if (log.request_state === 'running') {
    return <Badge variant="outline" className={cn(usageTableBadgeClass, 'gap-1.5 border-sky-500/25 bg-sky-500/10 text-sky-700 dark:text-sky-300')}>
      <span className="size-1.5 rounded-full bg-current motion-safe:animate-pulse" aria-hidden="true" />
      {t('usage.running')}{log.usage_estimated && <span className="text-[10px] opacity-75" title={t('usage.liveEstimateHint')}>{t('usage.estimated')}</span>}
    </Badge>
  }
  const dotColor = log.status_code === 200
    ? 'bg-emerald-500'
    : log.status_code === 429
      ? 'bg-amber-500 animate-pulse'
      : 'bg-rose-500 animate-pulse'

  const badge = (
    <span
      className={cn(
        'inline-flex h-[24px] items-center gap-1.5 rounded-full border px-2.5 font-sans text-[11.5px] font-medium leading-none tabular-nums shadow-[0_1px_1px_rgba(15,23,42,0.03)] transition-colors',
        getStatusBadgeClassName(log.status_code),
        log.status_code !== 200 ? 'cursor-help' : '',
      )}
    >
      <span className={cn('size-1.5 rounded-full', dotColor)} />
      <span>{log.status_code}</span>
    </span>
  )

  if (log.status_code === 200) {
    return badge
  }

  const message = log.error_message?.trim() || t('usage.statusErrorEmpty')
  const title = t('usage.statusErrorDetails')

  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span tabIndex={0} aria-label={`${log.status_code} ${message}`} className="inline-flex focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring">
          {badge}
        </span>
      </TooltipTrigger>
      <TooltipContent side="right" sideOffset={8} className="max-w-[360px] rounded-xl border border-slate-700 bg-slate-950 px-3.5 py-3 text-xs text-slate-50 shadow-xl backdrop-blur-md">
        <div className="space-y-1.5">
          <div className="font-semibold text-slate-300">{title}</div>
          <div className="font-mono text-[11px] tabular-nums text-slate-400">HTTP {log.status_code}</div>
          <div className="whitespace-pre-wrap break-words leading-relaxed text-slate-50">{message}</div>
        </div>
      </TooltipContent>
    </Tooltip>
  )
}

function UsageErrorSummaryCell({ log, mobile = false }: { log: UsageLog; mobile?: boolean }) {
  const { t } = useTranslation()
  const errorKind = log.upstream_error_kind?.trim() || ''
  const message = log.error_message?.trim() || ''
  const hasError = log.status_code >= 400 || Boolean(errorKind || message)

  if (!hasError) {
    return mobile ? null : <span className="text-muted-foreground/50">-</span>
  }

  return (
    <div
      className={cn(
        'min-w-0',
        mobile
          ? 'mt-2.5 rounded-lg border border-red-500/15 bg-red-500/5 px-3 py-2.5'
          : 'w-[260px] max-w-[24vw]',
      )}
    >
      <div className="flex min-w-0 items-center gap-1.5">
        <AlertTriangle className="size-3.5 shrink-0 text-amber-500" />
        <span className="truncate text-[11px] font-semibold text-foreground" title={errorKind || t('usage.unknownErrorKind')}>
          {errorKind || t('usage.unknownErrorKind')}
        </span>
        {log.is_retry_attempt ? (
          <Badge variant="outline" className="ml-auto shrink-0 gap-0.5 border-transparent bg-blue-500/12 px-1.5 py-0 text-[10px] text-blue-600 dark:bg-blue-500/20 dark:text-blue-300">
            <RotateCcw className="size-2.5" />
            #{Math.max(1, log.attempt_index)}
          </Badge>
        ) : null}
      </div>
      <div
        className={cn(
          'mt-1 break-words text-[11px] leading-relaxed text-muted-foreground',
          mobile ? 'line-clamp-3' : 'line-clamp-2',
        )}
        title={message || t('usage.statusErrorEmpty')}
      >
        {message || t('usage.statusErrorEmpty')}
      </div>
    </div>
  )
}

function UserAgentCell({ log, mobile = false }: { log: UsageLog; mobile?: boolean }) {
  const { t } = useTranslation()
  const clientUserAgent = log.client_user_agent?.trim() || ''
  const upstreamUserAgent = log.upstream_user_agent?.trim() || ''
  const hasAudit = Boolean(clientUserAgent || upstreamUserAgent || log.user_agent_overridden)
  const upstreamLabel = upstreamUserAgent || (hasAudit ? t('usage.userAgentNotSent') : '-')
  const statusLabel = !hasAudit
    ? t('usage.userAgentNotRecorded')
    : log.user_agent_overridden
      ? t('usage.userAgentOverridden')
      : t('usage.userAgentPreserved')

  if (!hasAudit && !log.request_id && !log.upstream_request_id && !log.imagegen_request_id) {
    return (
      <div className="font-mono text-[11px] text-muted-foreground/45" title={t('usage.userAgentNotRecorded')}>
        UA: -
      </div>
    )
  }

  const statusChip = hasAudit ? (
    <Badge
      variant="outline"
      className={`ml-auto shrink-0 border-transparent px-1.5 py-0 text-[10px] font-semibold ${
        log.user_agent_overridden
          ? 'bg-amber-500/12 text-amber-700 dark:bg-amber-500/20 dark:text-amber-300'
          : 'bg-emerald-500/12 text-emerald-700 dark:bg-emerald-500/20 dark:text-emerald-300'
      }`}
    >
      {statusLabel}
    </Badge>
  ) : null
  // 客户端与上游 UA 完全一致且未改写:合成一行(C=U),两行会重复同一串字符串白占行高。
  const sameUA = !log.user_agent_overridden && Boolean(clientUserAgent) && clientUserAgent === upstreamUserAgent

  const idLine = log.request_id ? (
    <div className="min-w-0 truncate text-muted-foreground" title={`Request ID: ${log.request_id}`}>
      ID: {log.request_id}
    </div>
  ) : null

  const content = sameUA ? (
    <div className={`${mobile ? 'w-full' : 'w-[260px] max-w-[28vw]'} font-mono text-[11px] leading-relaxed`}>
      {idLine}
      <div className="flex min-w-0 items-center gap-1.5" title={`${t('usage.clientUserAgent')} = ${t('usage.upstreamUserAgent')}`}>
        <span className="shrink-0 font-sans font-semibold text-muted-foreground">C=U</span>
        <span className="min-w-0 truncate text-foreground/80">{clientUserAgent}</span>
        {statusChip}
      </div>
    </div>
  ) : (
    <div className={`${mobile ? 'w-full' : 'w-[260px] max-w-[28vw]'} space-y-1 font-mono text-[11px] leading-relaxed`}>
      {idLine}
      <div className="flex min-w-0 items-center gap-1.5" title={t('usage.clientUserAgent')}>
        <span className="w-4 shrink-0 font-sans font-semibold text-muted-foreground">C</span>
        <span className="min-w-0 truncate text-foreground/80">{clientUserAgent || '-'}</span>
      </div>
      <div className="flex min-w-0 items-center gap-1.5" title={t('usage.upstreamUserAgent')}>
        <span className="w-4 shrink-0 font-sans font-semibold text-muted-foreground">U</span>
        <span className="min-w-0 truncate text-foreground/80">{upstreamLabel}</span>
        {statusChip}
      </div>
    </div>
  )

  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <div
          tabIndex={0}
          aria-label={`${t('usage.clientUserAgent')}: ${clientUserAgent || '-'}; ${t('usage.upstreamUserAgent')}: ${upstreamLabel}; ${statusLabel}`}
          className="cursor-help focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          {content}
        </div>
      </TooltipTrigger>
      <TooltipContent side="top" sideOffset={6} className="max-w-[440px] p-3">
        <div className="space-y-2 text-xs">
          <div>
            <div className="font-semibold text-background/70">{t('usage.clientUserAgent')}</div>
            <div className="mt-0.5 break-all font-mono leading-relaxed">{clientUserAgent || '-'}</div>
          </div>
          <div>
            <div className="font-semibold text-background/70">{t('usage.upstreamUserAgent')}</div>
            <div className="mt-0.5 break-all font-mono leading-relaxed">{upstreamLabel}</div>
          </div>
          {log.request_id ? <div className="break-all font-mono">Request ID: {log.request_id}</div> : null}
          {log.upstream_request_id ? <div className="break-all font-mono">Upstream ID: {log.upstream_request_id}</div> : null}
          {log.imagegen_request_id ? <div className="break-all font-mono">ImageGen ID: {log.imagegen_request_id}</div> : null}
          {log.upstream_proxy_name ? <div className="break-all">Proxy: {log.upstream_proxy_name}{log.upstream_proxy_id ? ` (#${log.upstream_proxy_id})` : ''}</div> : null}
          <div className="font-semibold">{statusLabel}</div>
          {log.via_websocket ? (
            <div className="leading-relaxed text-background/70">{t('usage.userAgentWebSocketHint')}</div>
          ) : null}
        </div>
      </TooltipContent>
    </Tooltip>
  )
}

// New usage rows resolve by immutable incident ID. Only historical rows without
// an ID fall back to the legacy nearest-timestamp inference endpoint.
function CyberPolicyDetailButton({ log }: { log: UsageLog }) {
  const { t } = useTranslation()
  const [open, setOpen] = useState(false)
  const [loading, setLoading] = useState(false)
  const [detail, setDetail] = useState<PromptPolicyIncidentDetailResponse | null>(null)
  const [legacyDetail, setLegacyDetail] = useState<PromptFilterLog | null>(null)
  const [legacyInferred, setLegacyInferred] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [loaded, setLoaded] = useState(false)

  const handleOpen = async () => {
    setOpen(true)
    if (loaded || loading) return
    setLoading(true)
    setError(null)
    try {
      if (log.prompt_policy_incident_id) {
        setDetail(await api.getPromptPolicyIncident(log.prompt_policy_incident_id))
      } else {
        const res = await api.matchPromptFilterLog({
          at: log.created_at,
          endpoint: log.endpoint,
          apiKeyId: log.api_key_id || undefined,
        })
        setLegacyDetail(res.log)
        setLegacyInferred(res.legacy_inferred)
      }
      setLoaded(true)
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setLoading(false)
    }
  }

  const incident = detail?.incident
  const content = (incident?.prompt_text || incident?.prompt_preview || legacyDetail?.full_text || legacyDetail?.text_preview || '').trim()
  const score = (value: number | null | undefined) => value === null || value === undefined ? t('usage.cyberPolicyUnscored') : String(value)

  return (
    <>
      <button
        type="button"
        onClick={() => void handleOpen()}
        title={t('usage.cyberPolicyViewContent')}
        className="inline-flex items-center gap-1 rounded-md border border-red-500/30 bg-red-500/10 px-1.5 py-0.5 text-[11px] font-medium text-red-600 transition-colors hover:bg-red-500/20 dark:text-red-300"
      >
        <ShieldAlert className="size-3" />
        cyber_policy
      </button>
      <Modal show={open} title={t('usage.cyberPolicyDetailTitle')} onClose={() => setOpen(false)}>
        <div className="space-y-3">
          <div className="flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground">
            <span className="font-mono text-foreground">{log.endpoint || '-'}</span>
            <span className="font-mono text-foreground">{log.model || '-'}</span>
            <span>{formatBeijingTime(log.created_at)}</span>
          </div>
          {log.error_message ? (
            <div className="rounded-md border border-red-500/20 bg-red-500/5 px-3 py-2 text-xs leading-relaxed text-red-700 dark:text-red-300">
              {log.error_message}
            </div>
          ) : null}
          {loading ? (
            <div className="py-6 text-center text-sm text-muted-foreground">{t('common.loading')}</div>
          ) : error ? (
            <div className="py-4 text-sm text-red-500">{error}</div>
          ) : incident ? (
            <div className="space-y-3">
              <div className="grid gap-2 text-xs sm:grid-cols-2 lg:grid-cols-3">
                <CyberPolicyField label={t('usage.cyberPolicyUpstreamResult')} value={`${incident.status_code || '-'} · ${incident.upstream_error_code || 'cyber_policy'}`} />
                <CyberPolicyField label={t('usage.cyberPolicyLocalResult')} value={`${t(`usage.cyberPolicyState.${incident.local_evaluation_state}`)} · ${t(`usage.cyberPolicyOutcome.${incident.local_outcome}`)}`} />
                <CyberPolicyField label={t('usage.cyberPolicyLocalMiss')} value={incident.local_miss ? t('promptFilter.testResultYes') : t('promptFilter.testResultNo')} danger={incident.local_miss} />
                <CyberPolicyField label={t('usage.cyberPolicyExecutionScore')} value={score(incident.local_score)} />
                <CyberPolicyField label={t('usage.cyberPolicyAuditScore')} value={score(incident.local_audit_score)} />
                <CyberPolicyField label={t('usage.cyberPolicyTransport')} value={`${incident.protocol || '-'} · ${incident.transport || '-'}`} />
                <CyberPolicyField label={t('usage.cyberPolicyAccountAttempt')} value={`${incident.account_id || '-'} · #${incident.attempt_index || '-'}`} />
                <CyberPolicyField label={t('usage.cyberPolicyReview')} value={incident.local_review_model ? `${incident.local_review_model} · ${incident.local_review_flagged ? t('promptFilter.testReviewFlagged') : t('promptFilter.testReviewCleared')}` : t('promptFilter.testReviewSkipped')} />
                <CyberPolicyField label={t('usage.cyberPolicyCandidate')} value={detail.candidate ? `${detail.candidate.status} · #${detail.candidate.id}` : '-'} />
              </div>
              {incident.local_evaluation_state === 'legacy_unknown' ? (
                <div className="rounded-md border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-700 dark:text-amber-300">{t('usage.cyberPolicyLegacyUnknown')}</div>
              ) : null}
              {(incident.local_reason || incident.local_reason_code) ? (
                <div className="rounded-md border border-border bg-muted/20 px-3 py-2 text-xs">
                  <div className="font-semibold text-muted-foreground">{t('usage.cyberPolicyReason')}</div>
                  <div className="mt-1 break-words">{incident.local_reason || incident.local_reason_code}</div>
                </div>
              ) : null}
              {detail.matches.length > 0 ? (
                <div>
                  <div className="mb-1.5 text-xs font-semibold text-muted-foreground">{t('usage.cyberPolicyMatches')}</div>
                  <div className="flex flex-wrap gap-1.5">
                    {detail.matches.map((match, index) => <Badge key={`${match.name}-${index}`} variant="secondary">{match.name} · {match.weight}</Badge>)}
                  </div>
                </div>
              ) : null}
              {content ? (
                <div>
                  <div className="mb-1.5 flex items-center justify-between">
                    <span className="text-xs font-semibold text-muted-foreground">{t('usage.cyberPolicyRequestContent')}</span>
                    <button type="button" onClick={() => void navigator.clipboard?.writeText(content)} className="text-xs font-medium text-primary hover:underline">{t('common.copy')}</button>
                  </div>
                  <pre className="max-h-[50vh] overflow-auto whitespace-pre-wrap break-words rounded-md border border-border bg-muted/30 p-3 text-xs leading-relaxed text-foreground">{content}</pre>
                </div>
              ) : null}
            </div>
          ) : content ? (
            <div className="space-y-2">
              {legacyInferred ? <div className="rounded-md border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-700 dark:text-amber-300">{t('usage.cyberPolicyLegacyInferred')}</div> : null}
              <div className="mb-1.5 flex items-center justify-between">
                <span className="text-xs font-semibold text-muted-foreground">{t('usage.cyberPolicyRequestContent')}</span>
                <button type="button" onClick={() => void navigator.clipboard?.writeText(content)} className="text-xs font-medium text-primary hover:underline">{t('common.copy')}</button>
              </div>
              <pre className="max-h-[50vh] overflow-auto whitespace-pre-wrap break-words rounded-md border border-border bg-muted/30 p-3 text-xs leading-relaxed text-foreground">{content}</pre>
            </div>
          ) : (
            <div className="py-4 text-sm text-muted-foreground">{t('usage.cyberPolicyNoDetail')}</div>
          )}
        </div>
      </Modal>
    </>
  )
}

function CyberPolicyField({ label, value, danger = false }: { label: string; value: string; danger?: boolean }) {
  return (
    <div className="rounded-md border border-border bg-muted/20 px-2.5 py-2">
      <div className="font-semibold text-muted-foreground">{label}</div>
      <div className={cn('mt-1 break-words font-mono text-foreground', danger && 'text-red-600 dark:text-red-300')}>{value}</div>
    </div>
  )
}

const usageTableHeadClass = 'text-[11.5px] font-medium text-muted-foreground'
const usageTableTextClass = 'text-[12.5px]'
const usageTableMonoClass = 'font-mono text-[12px] tabular-nums'
const usageTableNumClass = 'font-sans text-[12.5px] font-medium tabular-nums tracking-[-0.01em]'
const usageTableBadgeClass = 'text-[12px]'
const usageRequestTypeBadgeClass = 'shrink-0 gap-1 whitespace-nowrap text-[11px] font-semibold'

// UsageTimeCell 时间列双色:日期弱化、时分秒突出,扫表时先看到时间;整串仍在 title。
function UsageTimeCell({ value }: { value?: string | null }) {
  const full = formatBeijingTime(value)
  const m = /^(\d{4}-\d{2}-\d{2}) (\d{2}:\d{2}:\d{2})$/.exec(full)
  if (!m) return <span className="font-sans text-[12px] tabular-nums text-foreground/85">{full}</span>
  return (
    <span title={full} className="font-sans text-[12px] tabular-nums">
      <span className="text-[11px] font-normal text-muted-foreground/60">{m[1]}</span>
      <span className="ml-1.5 font-medium text-foreground/85">{m[2]}</span>
    </span>
  )
}

const LOCAL_CODEX_USAGE_ENDPOINT = 'codex-local'

function isLocalCodexReport(log: UsageLog): boolean {
  return log.inbound_endpoint === LOCAL_CODEX_USAGE_ENDPOINT
}

function UsageCacheCell({ log, align = 'end' }: { log: UsageLog; align?: 'start' | 'end' }) {
  const { t } = useTranslation()
  const created = log.cache_write_input_tokens
  if (!isLocalCodexReport(log) || typeof created !== 'number' || !Number.isFinite(created) || created <= 0) {
    return <UsageCacheBadges log={log} align={align} />
  }
  return (
    <div className={cn('flex flex-wrap items-center gap-1', align === 'start' ? 'justify-start' : 'justify-end')}>
      {log.cached_tokens > 0 && <UsageCacheBadges log={log} align={align} />}
      <Badge variant="outline" className="gap-1 whitespace-nowrap border-transparent bg-amber-500/12 text-[11px] font-semibold text-amber-800 dark:bg-amber-500/20 dark:text-amber-300">
        <DatabaseZap aria-hidden="true" className="size-3" />
        {t('usage.localCacheWriteInput', { tokens: formatTokens(created, true) })}
      </Badge>
    </div>
  )
}

function UsageTiming({ log }: { log: UsageLog }) {
  return <TimingCell log={localTimingLog(log)} knownOnly={isLocalCodexReport(log)} />
}

function UsageTokensPerSec({ log }: { log: UsageLog }) {
  const timing = localTimingLog(log)
  if (isLocalCodexReport(log) && (timing.first_token_ms <= 0 || timing.first_token_ms >= timing.duration_ms)) {
    return <span className="text-muted-foreground">—</span>
  }
  return <TokensPerSecCell log={timing} />
}

function localTimingLog(log: UsageLog): UsageLog {
  if (!isLocalCodexReport(log)) return log
  return {
    ...log,
    duration_ms: log.local_request_metadata?.duration_ms ?? 0,
    first_token_ms: log.local_request_metadata?.first_token_ms ?? 0,
    tokens_per_second: undefined,
  }
}

const localClientLabels = {
  cli: 'usage.localClientCli', desktop: 'usage.localClientDesktop',
  ide: 'usage.localClientIde', exec: 'usage.localClientExec',
} as const

const localSamplingLabels = {
  sampling: 'usage.localSampling',
  foreground_compaction: 'usage.localForegroundCompaction',
  background_compaction: 'usage.localBackgroundCompaction',
} as const

function UsageConversation({ log }: { log: UsageLog }) {
  return isLocalCodexReport(log) && !log.has_conversation
    ? <LocalCodexRequestDetails metadata={log.local_request_metadata} />
    : log.id > 0 && <ConversationDetails logId={log.id} />
}

function LocalCodexRequestDetails({ metadata }: { metadata?: LocalCodexRequestMetadata }) {
  const { t } = useTranslation()
  const [open, setOpen] = useState(false)
  if (!metadata) return null
  const clientLabel = metadata.client && t(localClientLabels[metadata.client])
  const metrics = [
    metadata.is_subagent === true ? t('usage.localSubagent') : null,
    metadata.context_window_tokens !== undefined ? t('usage.localContextWindow', { tokens: formatTokens(metadata.context_window_tokens, true) }) : null,
    metadata.sampling_kind ? t(localSamplingLabels[metadata.sampling_kind]) : null,
    metadata.attempt_number !== undefined ? t('usage.localAttempt', { count: metadata.attempt_number }) : null,
  ].filter(Boolean)
  const identifiers = ([
    ['usage.localSessionId', metadata.session_id],
    ['usage.localThreadId', metadata.thread_id],
    ['usage.localTurnId', metadata.turn_id],
    ['usage.localRequestId', metadata.request_id],
    ['usage.localResponseId', metadata.response_id],
  ] as const).filter(([, value]) => Boolean(value))
  const context = [clientLabel, ...metrics].filter(Boolean).join(' · ')
  if (identifiers.length === 0) return context ? <span className="text-[11px] text-muted-foreground">{context}</span> : null
  const heading = metadata.session_id
    ? t('usage.localSessionShort', { id: metadata.session_id.slice(0, 8) })
    : t('usage.localIdentifiers')
  return (
    <>
      <ConversationTrigger onClick={() => setOpen(true)}>{t('usage.localViewSession')}</ConversationTrigger>
      <Modal show={open} title={heading} onClose={() => setOpen(false)} bodyClassName="space-y-4">
        {context && <p className="text-sm text-muted-foreground">{context}</p>}
          <dl className="grid min-w-0 gap-3 text-sm">
            {identifiers.map(([label, value]) => (
              <div key={label}>
                <dt className="text-muted-foreground">{t(label)}</dt>
                <dd className="font-mono select-all break-all text-foreground">{value}</dd>
              </div>
            ))}
          </dl>
      </Modal>
    </>
  )
}

function LocalCodexTypeBadges({ metadata }: { metadata?: LocalCodexRequestMetadata }) {
  const { t } = useTranslation()
  if (!metadata) return null
  const speedLabel = (speed: LocalCodexSpeed) => speed === 'ultrafast'
    ? 'Ultrafast'
    : t(speed === 'fast' ? 'usage.billingTierFast' : 'usage.billingTierStandard')
  return (
    <>
      {typeof metadata.stream === 'boolean' && <StreamBadge stream={metadata.stream} />}
      {typeof metadata.via_websocket === 'boolean' && (
        <Badge variant="outline" className={usageTableBadgeClass}>{metadata.via_websocket ? 'WebSocket' : 'HTTP'}</Badge>
      )}
      {metadata.speed && (
        <Badge variant="outline" className={usageTableBadgeClass}>{speedLabel(metadata.speed)}</Badge>
      )}
      {metadata.requested_speed && metadata.requested_speed !== metadata.speed && (
        <Badge variant="outline" className={usageTableBadgeClass}>
          {t('usage.localRequestedSpeed', { speed: speedLabel(metadata.requested_speed) })}
        </Badge>
      )}
    </>
  )
}

function UsageReasoningEffort({ log }: { log: UsageLog }) {
  const { t } = useTranslation()
  const localReport = isLocalCodexReport(log)
  const source = localReport ? log.local_request_metadata : log
  const displayEffort = (effort?: string) => {
    const value = effort?.trim()
    return log.ultra && value?.toLowerCase() === 'ultra' ? 'xhigh' : value
  }
  const requested = displayEffort(source?.reasoning_effort)
  const effective = displayEffort(source?.effective_reasoning_effort)
  if (!localReport) return <ReasoningEffortBadge effort={requested} effectiveEffort={effective} />
  if (!requested && !effective) return null
  return (
    <ReasoningEffortBadge
      effort={requested}
      effectiveEffort={effective}
      label={requested ? undefined : effective}
      title={requested && !effective
        ? t('usage.localRequestedEffort', { effort: requested })
        : requested && effective !== requested
          ? t('usage.localEffortChanged', { requested, effective })
          : t('usage.localEffectiveEffort', { effort: effective })}
    />
  )
}

function LocalCodexReportBadge() {
  const { t } = useTranslation()
  return (
    <Badge
      variant="outline"
      className={cn(usageRequestTypeBadgeClass, 'border-teal-300 bg-teal-50 text-teal-800 dark:border-teal-700 dark:bg-teal-950 dark:text-teal-200')}
    >
      <Upload aria-hidden="true" className="size-3" />
      {t('usage.localCodexReport')}
    </Badge>
  )
}

// UsageEndpointText 端点列双色:公共前缀 /v1/ 弱化,真正区分请求类型的尾段突出。
function UsageEndpointText({ value }: { value: string }) {
  const m = /^(\/v\d+\/)(.+)$/.exec(value)
  if (!m) return <span className="text-muted-foreground">{value}</span>
  return (
    <>
      <span className="text-muted-foreground/50">{m[1]}</span>
      <span className="font-medium text-foreground/85">{m[2]}</span>
    </>
  )
}

function StreamBadge({ stream }: { stream: boolean }) {
  const { t } = useTranslation()
  return (
    <Badge
      variant="outline"
      className={cn(
        usageRequestTypeBadgeClass,
        stream
          ? 'border-indigo-300 bg-indigo-50 text-indigo-800 dark:border-indigo-700 dark:bg-indigo-950 dark:text-indigo-200'
          // 非流式是少数派,给琥珀色让它在一列 stream 里能被一眼挑出来
          : 'border-amber-300 bg-amber-50 text-amber-800 dark:border-amber-700 dark:bg-amber-950 dark:text-amber-200',
      )}
    >
      {stream && <Cloud aria-hidden="true" className="size-3" />}
      {t(stream ? 'usage.streamCall' : 'usage.nonStreamCall')}
    </Badge>
  )
}
function UsageRequestTypeBadges({ log }: { log: UsageLog }) {
  const { t } = useTranslation()
  return (
    <>
      {isLocalCodexReport(log) ? (
        <>
          <LocalCodexReportBadge />
          <LocalCodexTypeBadges metadata={log.local_request_metadata} />
        </>
      ) : <StreamBadge stream={log.stream} />}
      {log.generated_image && <Badge variant="outline" className={cn(usageRequestTypeBadgeClass, 'border-emerald-300 bg-emerald-50 text-emerald-800 dark:border-emerald-700 dark:bg-emerald-950 dark:text-emerald-200')}><ImageIcon aria-hidden="true" className="size-3" />图像生成</Badge>}
      {log.tool_call && !log.generated_image && (
        <Badge
          variant="outline"
          className={cn(usageRequestTypeBadgeClass, 'border-violet-300 bg-violet-50 text-violet-800 dark:border-violet-700 dark:bg-violet-950 dark:text-violet-200')}
        >
          <Wrench aria-hidden="true" className="size-3" />
          {t('usage.toolCall')}
        </Badge>
      )}
    </>
  )
}

const modelPieColors = [
  'var(--color-primary)',
  'var(--color-chart-2, #8b7bd8)',
  'var(--color-chart-3, #3aa7a3)',
  'var(--color-chart-4, #dba552)',
  'var(--color-chart-5, #dc829d)',
  'var(--color-muted-foreground)',
]

const PANEL_ACCENTS = {
  blue: { chip: 'bg-primary/10 text-primary', bar: 'bg-primary' },
  cyan: { chip: 'bg-cyan-500/10 text-cyan-700 dark:text-cyan-300', bar: 'bg-cyan-500' },
  violet: { chip: 'bg-violet-500/10 text-violet-600 dark:text-violet-300', bar: 'bg-violet-400' },
  amber: { chip: 'bg-amber-500/10 text-amber-700 dark:text-amber-300', bar: 'bg-amber-400' },
}
type PanelAccentKey = keyof typeof PANEL_ACCENTS

function PanelShell({ className, children }: { className?: string; children: ReactNode }) {
  return <Card className={cn('usage-insight-panel', className)}><CardContent className="usage-insight-content">{children}</CardContent></Card>
}

function PanelHeader({ accent, icon, title, description, trailing }: {
  accent: PanelAccentKey
  icon: ReactNode
  title: string
  description: string
  trailing?: ReactNode
}) {
  return (
    <div className="usage-panel-header">
      <div className={cn('usage-panel-icon', PANEL_ACCENTS[accent].chip)} aria-hidden="true">{icon}</div>
      <div className="usage-panel-title"><h3>{title}</h3><p title={description}>{description}</p></div>
      {trailing && <div className="usage-panel-actions">{trailing}</div>}
    </div>
  )
}

function AccentBar({ accent, ratio }: { accent: PanelAccentKey; ratio: number }) {
  return <div className="usage-share-track" aria-hidden="true"><div className={PANEL_ACCENTS[accent].bar} style={{ width: `${Math.max(0, Math.min(100, ratio * 100))}%` }} /></div>
}

function RankBadge({ rank }: { accent: PanelAccentKey; rank: number }) {
  return <span aria-hidden="true" className="usage-rank-badge">{String(rank).padStart(2, '0')}</span>
}

function EmptyPanel({ accent, icon, text }: { accent: PanelAccentKey; icon: ReactNode; text: string }) {
  return (
    <div className="usage-panel-empty">
      <div aria-hidden="true" className={cn('usage-panel-icon', PANEL_ACCENTS[accent].chip)}>{icon}</div>
      <p>{text}</p>
    </div>
  )
}

type UsageTableColumn = 'status' | 'error' | 'model' | 'account' | 'apiKey' | 'clientIp' | 'userAgent' | 'endpoint' | 'type' | 'token' | 'cost' | 'cached' | 'wsAcquire' | 'tokensPerSec' | 'timing' | 'time'

const USAGE_COLUMN_DEFINITIONS: Array<{ key: UsageTableColumn; labelKey: string }> = [
  { key: 'status', labelKey: 'usage.tableStatus' },
  { key: 'model', labelKey: 'usage.tableModel' },
  { key: 'account', labelKey: 'usage.tableAccount' },
  { key: 'apiKey', labelKey: 'usage.tableApiKey' },
  { key: 'clientIp', labelKey: 'usage.tableClientIP' },
  { key: 'userAgent', labelKey: 'usage.tableUserAgent' },
  { key: 'endpoint', labelKey: 'usage.tableEndpoint' },
  { key: 'type', labelKey: 'usage.tableType' },
  { key: 'token', labelKey: 'usage.tableToken' },
  { key: 'cached', labelKey: 'usage.tableCached' },
  { key: 'wsAcquire', labelKey: 'usage.tableWsAcquire' },
  { key: 'timing', labelKey: 'usage.tableTiming' },
  { key: 'tokensPerSec', labelKey: 'usage.tableTokensPerSec' },
  { key: 'cost', labelKey: 'usage.tableCost' },
  // 错误摘要宽度随内容波动，放倒数第二列避免撑开中段（issue #522）
  { key: 'error', labelKey: 'usage.tableError' },
  { key: 'time', labelKey: 'usage.tableTime' },
]

type UsageTableField = UsageTableColumn | 'conversation'

const DEFAULT_USAGE_COLUMN_ORDER: readonly UsageTableField[] = [...USAGE_COLUMN_DEFINITIONS.map((column) => column.key), 'conversation']
const USAGE_COLUMN_ORDER_KEY = 'codex2api:usage:column-order'
const RIGHT_ALIGNED_USAGE_COLUMNS = new Set<UsageTableField>(['token', 'cached', 'wsAcquire', 'timing', 'tokensPerSec', 'cost', 'time'])
const USAGE_COLUMN_HINTS: Partial<Record<UsageTableField, string>> = {
  wsAcquire: 'usage.wsAcquireTooltip',
  timing: 'usage.tableTimingHint',
  tokensPerSec: 'usage.tableTokensPerSecHint',
}

function getInitialUsageColumnOrder(): readonly UsageTableField[] {
  try {
    const stored: unknown = JSON.parse(localStorage.getItem(USAGE_COLUMN_ORDER_KEY) ?? 'null')
    if (Array.isArray(stored)) {
      const order = new Set<UsageTableField>(stored.filter((column) => DEFAULT_USAGE_COLUMN_ORDER.includes(column)))
      return [...order, ...DEFAULT_USAGE_COLUMN_ORDER.filter((column) => !order.has(column))]
    }
  } catch { /* ignore */ }
  return DEFAULT_USAGE_COLUMN_ORDER
}

const USAGE_VISIBLE_COLUMNS_KEY = 'codex2api:usage:visible-columns'
const DEFAULT_USAGE_VISIBLE_COLUMNS: Record<UsageTableColumn, boolean> = {
  status: true,
  error: true,
  model: true,
  account: true,
  apiKey: true,
  clientIp: true,
  userAgent: true,
  endpoint: true,
  type: true,
  token: true,
  cost: true,
  cached: true,
  // 取得连接耗时属于深挖排障信息，默认隐藏，需在列设置中手动开启
  wsAcquire: false,
  tokensPerSec: true,
  // 首字 + 总耗时聚合为「用时」一列
  timing: true,
  time: true,
}

function getInitialUsageVisibleColumns(): Record<UsageTableColumn, boolean> {
  try {
    const stored = localStorage.getItem(USAGE_VISIBLE_COLUMNS_KEY)
    if (stored) {
      const parsed = JSON.parse(stored)
      if (parsed && typeof parsed === 'object') {
        const defaults: Record<UsageTableColumn, boolean> = { ...DEFAULT_USAGE_VISIBLE_COLUMNS }
        for (const key of Object.keys(defaults) as UsageTableColumn[]) {
          if (key in parsed) defaults[key] = Boolean(parsed[key])
        }
        // 兼容旧版独立「首字 / 总耗时」列：任一开启则聚合列开启
        if (!('timing' in parsed)) {
          const oldFirst = 'firstToken' in parsed ? Boolean(parsed.firstToken) : true
          const oldDuration = 'duration' in parsed ? Boolean(parsed.duration) : true
          defaults.timing = oldFirst || oldDuration
        }
        return defaults
      }
    }
  } catch { /* ignore */ }
  return { ...DEFAULT_USAGE_VISIBLE_COLUMNS }
}

function persistUsageVisibleColumns(columns: Record<UsageTableColumn, boolean>) {
  try { localStorage.setItem(USAGE_VISIBLE_COLUMNS_KEY, JSON.stringify(columns)) } catch { /* ignore */ }
}

export default function Usage() {
  const { t } = useTranslation()
  const { toast, showToast } = useToast()
  const { confirm, confirmDialog } = useConfirmDialog()
  const [page, setPage] = useState(1)
  const [pageSize, setPageSize] = usePersistedPageSize('usage_logs', 20, DEFAULT_PAGE_SIZE_OPTIONS)
  const [clearing, setClearing] = useState(false)
  const [timeRange, setTimeRange] = useState<UsageTimeRangeKey>(getInitialUsageRange)
  const [customRange, setCustomRange] = useState<CustomRange | null>(getInitialUsageCustomRange)
  const [showCustomPopover, setShowCustomPopover] = useState(false)
  const customChipRef = useRef<HTMLButtonElement>(null)
  const [logs, setLogs] = useState<UsageLog[]>([])
  const [insertedLogKeys, setInsertedLogKeys] = useState<Set<string>>(new Set())
  const previousLogViewRef = useRef<{ load: unknown; keys: Set<string> } | null>(null)
  const logRowKeys = useMemo(() => usageRowKeys(logs), [logs])
  const runningCount = logs.filter((log) => log.request_state === 'running').length
  const [logsTotal, setLogsTotal] = useState(0)
  const [logsLoading, setLogsLoading] = useState(false)
  const [errorSummary, setErrorSummary] = useState<OpsErrorSummary | null>(null)
  const [hasShownErrorSummary, setHasShownErrorSummary] = useState(false)
  const [searchInput, setSearchInput] = useState('')
  const [searchQuery, setSearchQuery] = useState('')
  const [filterStatus, setFilterStatus] = useState<UsageStatusFilter>('')
  const [filterModel, setFilterModel] = useState('')
  const [filterEndpoint, setFilterEndpoint] = useState<readonly string[]>(USAGE_ENDPOINTS)
  const [filterApiKeyId, setFilterApiKeyId] = useState('')
  const [filterAccountId, setFilterAccountId] = useState(getInitialUsageAccountID)
  // 从表格行点击进入账号筛选时记住邮箱/名称,筛选 chip 显示可读身份而不是裸 ID;URL 带入的只有 ID。
  const [filterAccountLabel, setFilterAccountLabel] = useState('')
  const [filterFast, setFilterFast] = useState<readonly string[]>(USAGE_BINARY_OPTIONS)
  const [filterUltra, setFilterUltra] = useState<readonly string[]>(USAGE_BINARY_OPTIONS)
  const [filterModelMismatch, setFilterModelMismatch] = useState<readonly string[]>(USAGE_BINARY_OPTIONS)
  // 关闭「显示上游模型不一致」后，筛选参数不再带上这项；ref 让筛选回调不用等设置加载完再重建。
  const showUpstreamModelMismatchRef = useRef(true)
  const [filterType, setFilterType] = useState<readonly string[]>(DEFAULT_USAGE_TYPES)
  const [filterErrorKind, setFilterErrorKind] = useState<readonly string[]>(USAGE_ERROR_KINDS)
  const [filterRetry, setFilterRetry] = useState<readonly string[]>(USAGE_BINARY_OPTIONS)
  const [filterTransport, setFilterTransport] = useState<readonly string[]>(USAGE_TRANSPORTS)
  const [showAdvancedFilters, setShowAdvancedFilters] = useState(false)
  const [apiKeys, setAPIKeys] = useState<APIKeyRow[]>([])
  const [modelOptions, setModelOptions] = useState<string[]>([])
  const [grokModelOptions, setGrokModelOptions] = useState<string[]>([])
  const [claudeModelOptions, setClaudeModelOptions] = useState<string[]>([])
  const [apiKeyLoadFailed, setAPIKeyLoadFailed] = useState(false)
  const showFastFilter = true
  const pageSizeOptions = DEFAULT_PAGE_SIZE_OPTIONS
  const searchTimer = useRef<ReturnType<typeof setTimeout>>(null)
  const [visibleColumns, setVisibleColumns] = useState<Record<UsageTableColumn, boolean>>(getInitialUsageVisibleColumns)
  const [columnOrder, setColumnOrder] = useState(getInitialUsageColumnOrder)
  const [selectedColumn, setSelectedColumn] = useState<UsageTableField | null>(null)
  const [dropColumn, setDropColumn] = useState<UsageTableField | null>(null)
  const draggedColumn = useRef<UsageTableField | null>(null)
  const columnHandleToFocus = useRef<HTMLButtonElement | null>(null)
  const configurableColumnOrder = columnOrder.filter((column) => column !== 'conversation')
  const displayedColumns = columnOrder.filter((column) => column === 'conversation' || visibleColumns[column])

  const moveUsageColumn = (source: UsageTableField, target: UsageTableField) => {
    if (source === target) return
    setColumnOrder((current) => {
      const next = current.filter((column) => column !== source)
      next.splice(current.indexOf(target), 0, source)
      return next
    })
  }

  const clearColumnDrag = () => {
    draggedColumn.current = null
    setDropColumn(null)
  }

  // 列设置菜单与账号管理页共用同一个组件，标签按当前语言从列定义里取。
  const usageColumnLabels = useMemo(
    () => Object.fromEntries(USAGE_COLUMN_DEFINITIONS.map((column) => [column.key, t(column.labelKey)])) as Record<UsageTableColumn, string>,
    [t],
  )
  const [showAnalysis, setShowAnalysis] = useState(getInitialAnalysisVisibility)
  const [channel, setChannel] = useUsageChannel()
  const loadModelOverview = useCallback(async () => {
    const stats = await api.getUsageStats({ channel: channel || undefined })
    return { channel, stats }
  }, [channel])
  const { data: modelOverview, reloadSilently: refreshModelOverview } = useDataLoader<{
    channel: typeof channel
    stats: UsageStats
  } | null>({ initialData: null, load: loadModelOverview, enabled: showAnalysis })
  const [insightsChart, setInsightsChart] = useState<ChartAggregation | null>(null)
  const [insightsChartLoading, setInsightsChartLoading] = useState(false)

  const insightsBucketMinutes = useMemo(() => {
    if (timeRange === 'custom' && customRange) {
      const spanHours = Math.max(1, (Date.parse(customRange.end) - Date.parse(customRange.start)) / 3_600_000)
      if (spanHours <= 2) return 5
      if (spanHours <= 12) return 30
      if (spanHours <= 48) return 60
      if (spanHours <= 24 * 10) return 360
      return 1440
    }
    if (timeRange === 'today') return 60
    return getBucketConfig((timeRange === 'custom' ? '24h' : timeRange) as TimeRangeKey).bucketMinutes
  }, [timeRange, customRange])

  // 搜索防抖：输入停止 400ms 后触发查询
  const handleSearchChange = useCallback((value: string) => {
    setSearchInput(value)
    if (searchTimer.current) clearTimeout(searchTimer.current)
    searchTimer.current = setTimeout(() => {
      setSearchQuery(value.trim())
      setPage(1)
    }, 400)
  }, [])

  useEffect(() => () => {
    if (searchTimer.current) clearTimeout(searchTimer.current)
  }, [])

  const loadAPIKeys = useCallback(async () => {
    try {
      const response = await api.getAPIKeys({ view: 'lite' })
      setAPIKeys(response.keys ?? [])
      setAPIKeyLoadFailed(false)
    } catch {
      setAPIKeys([])
      setAPIKeyLoadFailed(true)
    }
  }, [])

  // 维度筛选(时间范围 + 账号/密钥/模型/端点/搜索/形态):区间卡片、趋势图与下方请求记录共用。
  // 状态类筛选(成功/错误/状态码)单独拼进列表参数,不影响卡片——卡片本身就按成功/错误拆分。
  const buildDimensionFilterParams = useCallback(() => {
    const { start, end } = resolveRangeISO(timeRange, customRange)
    return {
      start,
      end,
      q: searchQuery || undefined,
      model: filterModel || undefined,
      endpoint: hasAllUsageOptions(filterEndpoint, USAGE_ENDPOINTS) ? undefined : filterEndpoint,
      apiKeyId: filterApiKeyId || undefined,
      accountId: filterAccountId || undefined,
      fast: usageBooleanFilter(filterFast),
      ultra: usageBooleanFilter(filterUltra),
      upstreamModelMismatch: showUpstreamModelMismatchRef.current ? usageBooleanFilter(filterModelMismatch) : undefined,
      types: filterType.includes('stream') && filterType.includes('sync') ? undefined : filterType,
      channel: channel || undefined,
      retry: usageBooleanFilter(filterRetry),
      viaWebsocket: filterTransport.length === 1 ? String(filterTransport[0] === 'ws') : undefined,
      noMatches: [filterEndpoint, filterType, filterFast, filterUltra, filterRetry, filterTransport].some((values) => values.length === 0)
        || (showUpstreamModelMismatchRef.current && filterModelMismatch.length === 0),
    }
  }, [timeRange, customRange, searchQuery, filterModel, filterEndpoint, filterApiKeyId, filterAccountId, filterFast, filterUltra, filterModelMismatch, filterType, channel, filterRetry, filterTransport])

  const buildLogFilterParams = useCallback(() => {
    const dimensions = buildDimensionFilterParams()
    return {
      ...dimensions,
      includeToolCalls: filterType.includes(TOOL_CALL_USAGE_TYPE),
      noMatches: dimensions.noMatches || filterErrorKind.length === 0,
      status: filterStatus && filterStatus !== 'error' ? filterStatus : undefined,
      errorOnly: filterStatus === 'error' ? 'true' : undefined,
      errorKind: hasAllUsageOptions(filterErrorKind, USAGE_ERROR_KINDS) ? undefined : filterErrorKind,
    }
  }, [buildDimensionFilterParams, filterType, filterStatus, filterErrorKind])

  // 选中某个账号(或密钥/模型/搜索)后,卡片只统计命中的请求;累计字段始终全局。
  // 若 loadStats 依赖 buildDimensionFilterParams,则每次筛选变化都会让 useDataLoader
  // 以非静默方式自动重跑,把整页换成骨架屏、卸载搜索框并丢失焦点,表现为"每输入一个字都像刷新页面"。
  // 因此 loadStats 保持稳定引用(从 ref 读取最新筛选),首次加载仍走全页骨架屏,
  // 后续筛选变化由下方 useEffect 用 reloadSilently 原地静默刷新,搜索框焦点不丢失。
  const statsFilterParamsRef = useRef(buildDimensionFilterParams)
  statsFilterParamsRef.current = buildDimensionFilterParams
  // 每次维度筛选变化加一;加载结果带上发起时的版本号,用来判断卡片上的数字是不是当前筛选的。
  const statsFiltersVersionRef = useRef(0)
  const [statsFiltersVersion, setStatsFiltersVersion] = useState(0)
  const [statsLoadError, setStatsLoadError] = useState<string | null>(null)

  const loadStats = useCallback(async () => {
    const version = statsFiltersVersionRef.current
    const filters = statsFilterParamsRef.current()
    const [stats, settings] = await Promise.all([
      api.getUsageStats(filters),
      api.getSettings().catch((): SystemSettings | null => null),
    ])
    return { stats, settings, version, filters }
  }, [])

  const { data, loading, error, reload, reloadSilently } = useDataLoader<{
    stats: UsageStats | null
    settings: SystemSettings | null
    version: number
    filters: ReturnType<typeof buildDimensionFilterParams> | null
  }>({
    initialData: { stats: null, settings: null, version: 0, filters: null },
    load: loadStats,
    onError: setStatsLoadError,
  })

  useEffect(() => {
    setStatsLoadError(null)
  }, [data])

  // 维度筛选(时间范围/账号/密钥/模型/端点/搜索/形态)变化时,静默原地刷新统计卡片:
  // 保留页面与搜索框焦点,避免整页骨架屏闪烁;首次加载已由 useDataLoader 全页骨架屏承担。
  const statsFiltersFirstRunRef = useRef(true)
  useEffect(() => {
    if (statsFiltersFirstRunRef.current) {
      statsFiltersFirstRunRef.current = false
      return
    }
    statsFiltersVersionRef.current += 1
    setStatsFiltersVersion(statsFiltersVersionRef.current)
    setStatsLoadError(null)
    void reloadSilently()
  }, [buildDimensionFilterParams, reloadSilently])

  // 服务端分页加载日志
  const logsRequestRef = useRef(0)
  const logFilterRef = useRef(buildLogFilterParams)
  logFilterRef.current = buildLogFilterParams
  const logPageRef = useRef({ page, pageSize })
  logPageRef.current = { page, pageSize }
  const loadLogs = useCallback(async (silent = false) => {
    const request = ++logsRequestRef.current
    const filter = buildLogFilterParams
    if (!silent) setLogsLoading(true)
    try {
      const res = await api.getUsageLogsPaged({
        ...buildLogFilterParams(),
        page,
        pageSize,
      })
      if (request !== logsRequestRef.current || filter !== logFilterRef.current ||
          page !== logPageRef.current.page || pageSize !== logPageRef.current.pageSize) return
      const nextLogs = mergePendingUsage(res.logs ?? [], res.pending_logs ?? [])
      const nextKeys = new Set(usageRowKeys(nextLogs).values())
      const previous = previousLogViewRef.current
      setInsertedLogKeys(previous?.load === loadLogs
        ? new Set([...nextKeys].filter((key) => !previous.keys.has(key)))
        : new Set())
      previousLogViewRef.current = { load: loadLogs, keys: nextKeys }
      setLogs(nextLogs)
      setLogsTotal(res.total ?? 0)
    } catch {
      // 静默容错
    } finally {
      if (request === logsRequestRef.current) setLogsLoading(false)
    }
  }, [buildLogFilterParams, page, pageSize])

  const summaryRequestRef = useRef(0)
  const loadErrorSummary = useCallback(async () => {
    const request = ++summaryRequestRef.current
    const filter = buildLogFilterParams
    try {
      const params = buildLogFilterParams()
      const summary = await api.getUsageLogsErrorSummary({
        ...params,
        status: undefined,
        errorOnly: undefined,
      })
      if (request === summaryRequestRef.current && filter === logFilterRef.current) {
        setErrorSummary(summary)
        if (summary.total_errors > 0) setHasShownErrorSummary(true)
      }
    } catch {
      if (request === summaryRequestRef.current && filter === logFilterRef.current) setErrorSummary(null)
    }
  }, [buildLogFilterParams])

  // 首次加载 + timeRange/page 变更时重新拉取日志
  useEffect(() => {
    void loadLogs()
  }, [loadLogs])

  useEffect(() => {
    void loadErrorSummary()
  }, [loadErrorSummary])

  useEffect(() => {
    void loadAPIKeys()
  }, [loadAPIKeys])

  useEffect(() => {
    let active = true
    const loadModels = async () => {
      try {
        const response = await api.getModels()
        if (!active) return
        const models = response.items && response.items.length > 0
          ? response.items.filter((item) => item.enabled).map((item) => item.id)
          : response.models ?? []
        setModelOptions(models)
        setGrokModelOptions(response.grok_models ?? [])
        setClaudeModelOptions(response.claude_models ?? [])
      } catch {
        if (active) {
          setModelOptions([])
          setGrokModelOptions([])
          setClaudeModelOptions([])
        }
      }
    }
    void loadModels()
    return () => {
      active = false
    }
  }, [])

  useAutoRefresh(async () => {
    await Promise.all([reloadSilently(), loadLogs(true), loadErrorSummary(), showAnalysis && refreshModelOverview()])
  }, 15_000, !loading && !logsLoading, { topics: ['usage', 'settings'] })

  useAutoRefresh(() => loadLogs(true), 60_000, !loading && !logsLoading, {
    topics: ['requests'], minEventIntervalMs: 500,
  })

  useEffect(() => {
    persistUsageVisibleColumns(visibleColumns)
  }, [visibleColumns])

  useLayoutEffect(() => {
    columnHandleToFocus.current?.focus()
    columnHandleToFocus.current = null
  }, [columnOrder])

  useEffect(() => {
    try { localStorage.setItem(USAGE_COLUMN_ORDER_KEY, JSON.stringify(columnOrder)) } catch { /* ignore */ }
  }, [columnOrder])

  useEffect(() => {
    persistAnalysisVisibility(showAnalysis)
  }, [showAnalysis])

  const { stats, settings } = data
  const currentModelOverview = modelOverview?.channel === channel ? modelOverview.stats : undefined
  const gatewayQuotaPlans = currentModelOverview?.quota_plans?.filter((plan) => plan.source !== 'codex-local') ?? []
  const quotaPlans = stats?.quota_plans ?? []
  const quotaRates = new Map(quotaPlans.filter((item) => item.source !== 'codex-local')
    .map(({ plan, usd_per_percent }) => [plan, usd_per_percent]))
  const localQuotaPlans = quotaPlans.filter((item) => item.source === 'codex-local')
  const quotaRateForLog = (log: UsageLog) => {
    if (log.quota_usd_per_percent) return log.quota_usd_per_percent
    if (!isLocalCodexReport(log) || log.quota_plan) return quotaRates.get(log.quota_plan ?? '')
    const reference = log.local_quota_reference
    if (!reference) return undefined
    const matching = localQuotaPlans.filter((plan) => plan.pool_id === reference.pool_id &&
      (!reference.plan || plan.plan === reference.plan))
    return matching.length === 1 ? matching[0].usd_per_percent : undefined
  }
  // 卡片还停留在上一组筛选的结果上:加载中先压暗,加载失败(慢库超时等)就遮住旧数字,
  // 不能让旧区间的数字顶着新区间的标签显示。
  const statsOutdated = data.version !== statsFiltersVersion
  const statsOutdatedFailed = statsOutdated && statsLoadError !== null

  // 跟随已返回的统计快照刷新，复用同一组起止时间和维度。切换筛选后不再展示旧趋势。
  useEffect(() => {
    if (!showAnalysis || statsOutdated || !data.filters) {
      setInsightsChart(null)
      return
    }
    const controller = new AbortController()
    setInsightsChartLoading(true)
    void api.getChartData({
      ...data.filters,
      bucketMinutes: insightsBucketMinutes,
      signal: controller.signal,
    }).then((chart) => {
      if (!controller.signal.aborted) setInsightsChart(chart)
    }).catch(() => {
      if (!controller.signal.aborted) setInsightsChart(null)
    }).finally(() => {
      if (!controller.signal.aborted) setInsightsChartLoading(false)
    })
    return () => controller.abort()
  }, [showAnalysis, statsOutdated, data.filters, insightsBucketMinutes])

  const showFullUsageNumbers = settings?.show_full_usage_numbers ?? false
  const showUpstreamModelMismatch = settings?.show_upstream_model_mismatch !== false
  showUpstreamModelMismatchRef.current = showUpstreamModelMismatch

  useEffect(() => {
    if (!showUpstreamModelMismatch && filterModelMismatch !== USAGE_BINARY_OPTIONS) {
      setFilterModelMismatch(USAGE_BINARY_OPTIONS)
      setPage(1)
    }
  }, [showUpstreamModelMismatch, filterModelMismatch])
  const totalPages = Math.max(1, Math.ceil(logsTotal / pageSize))
  const currentPage = Math.min(page, totalPages)

  useEffect(() => {
    if (page > totalPages) {
      setPage(totalPages)
    }
  }, [page, totalPages])

  const cumulativeRequests = stats?.total_requests ?? 0
  const cumulativeTokens = stats?.total_tokens ?? 0
  const cumulativeAccountBilled = stats?.total_account_billed ?? 0
  const cumulativeUserBilled = stats?.total_user_billed ?? 0
  const rangeRequests = stats?.today_requests ?? 0
  const rangeTokens = stats?.today_tokens ?? 0
  const rangeInputTokens = stats?.today_input_tokens ?? stats?.today_prompt_tokens ?? 0
  const rangeCompletionTokens = stats?.today_completion_tokens ?? 0
  const rangeAccountBilled = stats?.today_account_billed ?? 0
  const rangeUserBilled = stats?.today_user_billed ?? 0
  const modelStats = currentModelOverview?.model_stats ?? stats?.model_stats ?? []
  // 下拉选项按渠道累积本会话见过的模型，保留曾出现在请求记录里的模型。
  const seenModelsRef = useRef<Record<string, string[]>>({})
  const seenModels = useMemo(() => {
    const bucket = seenModelsRef.current[channel] ?? []
    const merged = [...bucket]
    for (const item of modelStats) {
      const key = (item.model || '').trim()
      if (key && key !== 'unknown' && !merged.includes(key)) merged.push(key)
    }
    seenModelsRef.current[channel] = merged
    return merged
  }, [modelStats, channel])
  // 下拉选项跟随渠道过滤：codex 只列 Codex manifest 目录，grok 只列 Grok 账号声明模型，
  // 全部渠道两者都列；再并上当前范围实际用过的模型（统计已按渠道过滤），去重后目录顺序优先。
  const modelFilterOptions = useMemo(() => {
    const seen = new Set<string>()
    const merged: string[] = []
    const catalog = channel === 'grok'
      ? grokModelOptions
      : channel === 'codex'
        ? modelOptions
        : channel === 'claude'
          ? claudeModelOptions
          : [...modelOptions, ...grokModelOptions, ...claudeModelOptions]
    for (const m of catalog) {
      const key = m.trim()
      if (key && !seen.has(key)) { seen.add(key); merged.push(key) }
    }
    for (const key of seenModels) {
      if (!seen.has(key)) { seen.add(key); merged.push(key) }
    }
    // 从表格行点进来的模型可能不在目录里,补进选项让下拉能显示当前选中值。
    if (filterModel && !seen.has(filterModel)) merged.push(filterModel)
    return merged
  }, [modelOptions, grokModelOptions, claudeModelOptions, seenModels, channel, filterModel])
  const featureStats = stats?.feature_stats
  const endpointStats = stats?.endpoint_stats ?? []
  const apiKeyStats = stats?.api_key_stats ?? []
  const rpm = stats?.rpm ?? 0
  const tpm = stats?.tpm ?? 0
  const errorRate = stats?.error_rate ?? 0
  const avgDurationMs = stats?.avg_duration_ms ?? 0
  const successRequests = rangeRequests - Math.round(rangeRequests * errorRate / 100)
  const showAPIKeyFilter = !apiKeyLoadFailed && apiKeys.length > 0
  const advancedFilterActive = {
    endpoint: !hasAllUsageOptions(filterEndpoint, USAGE_ENDPOINTS),
    type: !hasAllUsageOptions(filterType, DEFAULT_USAGE_TYPES),
    fast: filterFast.length !== USAGE_BINARY_OPTIONS.length,
    ultra: filterUltra.length !== USAGE_BINARY_OPTIONS.length,
    mismatch: showUpstreamModelMismatch && filterModelMismatch.length !== USAGE_BINARY_OPTIONS.length,
    error: !hasAllUsageOptions(filterErrorKind, USAGE_ERROR_KINDS),
    retry: filterRetry.length !== USAGE_BINARY_OPTIONS.length,
    transport: filterTransport.length !== USAGE_TRANSPORTS.length,
  }
  const advancedFilterCount = Object.values(advancedFilterActive).filter(Boolean).length
  const hasActiveFilters = Boolean(
    searchInput || filterStatus || filterModel || filterApiKeyId || filterAccountId || advancedFilterCount,
  )
  const statusFilterOptions: Array<{ value: UsageStatusFilter; label: string; tone?: string }> = [
    { value: '', label: t('usage.statusAll') },
    { value: '2xx', label: t('usage.statusSuccess'), tone: 'text-emerald-600 dark:text-emerald-300' },
    { value: 'error', label: t('usage.statusErrors'), tone: 'text-red-600 dark:text-red-300' },
    { value: '4xx', label: '4xx', tone: 'text-amber-600 dark:text-amber-300' },
    { value: '5xx', label: '5xx', tone: 'text-red-600 dark:text-red-300' },
    { value: '500', label: '500', tone: 'text-red-600 dark:text-red-300' },
    { value: '401', label: '401', tone: 'text-red-600 dark:text-red-300' },
    { value: '429', label: '429', tone: 'text-amber-600 dark:text-amber-300' },
    { value: '499', label: '499', tone: 'text-slate-600 dark:text-slate-300' },
  ]
  const apiKeyOptions = [
    { label: t('usage.allApiKeys'), value: '' },
    ...apiKeys.map((apiKey) => ({ label: formatAPIKeyOptionLabel(apiKey), value: String(apiKey.id) })),
  ]
  // 顶部主卡片展示当前区间; total_* 保留为清空日志基线叠加后的累计值。
  const rangeLabel = timeRange === 'custom'
    ? t('usage.customRange')
    : timeRange === 'today'
      ? t('usage.today')
    : t(`dashboard.timeRange${timeRange.toUpperCase()}`)
  const rangeRequestsLabel = t('usage.rangeRequestsCard', { range: rangeLabel })
  const rangeTokensLabel = t('usage.rangeTokensCard', { range: rangeLabel })
  const rangeCostLabel = t('usage.rangeCostCard', { range: rangeLabel })
  const resetLogFilters = () => {
    setSearchInput('')
    setSearchQuery('')
    setFilterStatus('')
    setFilterModel('')
    setFilterEndpoint(USAGE_ENDPOINTS)
    setFilterApiKeyId('')
    setFilterAccountId('')
    setFilterAccountLabel('')
    setFilterType(DEFAULT_USAGE_TYPES)
    setFilterFast(USAGE_BINARY_OPTIONS)
    setFilterUltra(USAGE_BINARY_OPTIONS)
    setFilterModelMismatch(USAGE_BINARY_OPTIONS)
    setFilterErrorKind(USAGE_ERROR_KINDS)
    setFilterRetry(USAGE_BINARY_OPTIONS)
    setFilterTransport(USAGE_TRANSPORTS)
    setPage(1)
  }

  // 表格行的账号/模型可点击:点一下按它筛选,再点同一个取消。
  const toggleAccountFilter = useCallback((log: UsageLog) => {
    if (!(log.account_id > 0)) return
    const nextId = String(log.account_id)
    if (filterAccountId === nextId) {
      setFilterAccountId('')
      setFilterAccountLabel('')
    } else {
      setFilterAccountId(nextId)
      setFilterAccountLabel(log.account_email?.trim() || log.account_name?.trim() || '')
    }
    setPage(1)
  }, [filterAccountId])
  const toggleModelFilter = useCallback((model: string | undefined) => {
    const next = (model || '').trim()
    if (!next) return
    setFilterModel((current) => (current === next ? '' : next))
    setPage(1)
  }, [])

  return (
    <StateShell
      variant="page"
      loading={loading}
      error={error}
      onRetry={() => { void reload(); void loadLogs(); void loadErrorSummary(); void loadAPIKeys() }}
      loadingTitle={t('usage.loadingTitle')}
      loadingDescription={t('usage.loadingDesc')}
      errorTitle={t('usage.errorTitle')}
    >
      <>
        <PageHeader
          title={t('usage.title')}
          description={t('usage.description')}
          onRefresh={() => { void reload(); void loadLogs(); void loadErrorSummary(); void loadAPIKeys(); if (showAnalysis) void refreshModelOverview() }}
          titleAdornment={<ChannelFilter value={channel} onChange={setChannel} />}
          actions={
            <>
            <ConversationRetentionSettings />
            <Button
              variant="outline"
              aria-pressed={showAnalysis}
              onClick={() => setShowAnalysis((v) => !v)}
            >
              <BarChart3 className="size-3.5" />
              {showAnalysis ? t('usage.hideAnalysis') : t('usage.showAnalysis')}
            </Button>
            </>
          }
        />

        <div key={channel || 'all'} className="space-y-6 animate-channel-switch-in">
        <div className="relative space-y-6 [overflow-anchor:none]">
        {statsOutdatedFailed && (
          <div role="alert" className="absolute inset-0 z-10 flex items-start justify-center rounded-xl bg-background/85 p-6 backdrop-blur-sm">
            <div className="flex max-w-xl flex-col items-center gap-3 text-center text-sm">
              <div className="flex items-center gap-2 font-semibold text-foreground">
                <AlertTriangle className="size-4 shrink-0 text-amber-500" />
                {t('usage.statsLoadFailed')}
              </div>
              <div className="break-words text-xs text-muted-foreground">{statsLoadError}</div>
              <Button size="sm" variant="outline" onClick={() => { setStatsLoadError(null); void reloadSilently() }}>
                <RefreshCw className="size-3.5" />
                {t('common.retry')}
              </Button>
            </div>
          </div>
        )}
        <div className={cn('space-y-6 transition-opacity', statsOutdated && 'opacity-60')} aria-busy={statsOutdated && !statsOutdatedFailed}>
        {/* Stat overview: 6 metrics in a single row */}
        <div className="grid grid-cols-2 gap-3 md:grid-cols-3 xl:grid-cols-6">
          <Card className="min-w-0 rounded-2xl border-border/75 bg-card py-0 shadow-2xs transition-colors hover:border-border">
            <CardContent className={usageStatCardContentClass}>
              <div className="flex items-center justify-between gap-2">
                <span className="truncate text-[11.5px] font-medium text-muted-foreground">{rangeRequestsLabel}</span>
                <div className="flex size-8 shrink-0 items-center justify-center rounded-lg bg-primary/10 text-primary ring-1 ring-primary/15">
                  <Activity className="size-3.5" />
                </div>
              </div>
              <div className={usageStatValueClass}>
                {formatTokens(rangeRequests, showFullUsageNumbers)}
              </div>
              <div className="mt-auto flex flex-wrap items-center gap-x-2 gap-y-0.5 border-t border-border/45 pt-2 text-[11px] leading-snug text-muted-foreground tabular-nums">
                <span className="text-emerald-600 dark:text-emerald-400">● {t('usage.success')} {formatTokens(successRequests, showFullUsageNumbers)}</span>
                <span>· {t('usage.cumulative')} {formatTokens(cumulativeRequests, showFullUsageNumbers)}</span>
              </div>
            </CardContent>
          </Card>

          <Card className="min-w-0 rounded-2xl border-border/75 bg-card py-0 shadow-2xs transition-colors hover:border-border">
            <CardContent className={usageStatCardContentClass}>
              <div className="flex items-center justify-between gap-2">
                <span className="truncate text-[11.5px] font-medium text-muted-foreground">{rangeTokensLabel}</span>
                <div className="flex size-8 shrink-0 items-center justify-center rounded-lg bg-sky-500/12 text-sky-600 ring-1 ring-sky-500/20 dark:text-sky-400">
                  <Box className="size-3.5" />
                </div>
              </div>
              <div className={usageStatValueClass}>
                {formatTokens(rangeTokens, showFullUsageNumbers)}
              </div>
              <div className="mt-auto flex flex-wrap items-center gap-x-2 gap-y-0.5 border-t border-border/45 pt-2 text-[11px] leading-snug text-muted-foreground tabular-nums">
                <span>↓{formatTokens(rangeInputTokens, showFullUsageNumbers)}</span>
                <span>↑{formatTokens(rangeCompletionTokens, showFullUsageNumbers)}</span>
                <span>· {t('usage.cumulative')} {formatTokens(cumulativeTokens, showFullUsageNumbers)}</span>
              </div>
            </CardContent>
          </Card>

          <Card className="min-w-0 rounded-2xl border-border/75 bg-card py-0 shadow-2xs transition-colors hover:border-border">
            <CardContent className={usageStatCardContentClass}>
              <div className="flex items-center justify-between gap-2">
                <span className="truncate text-[11.5px] font-medium text-muted-foreground">{rangeCostLabel}</span>
                <div className="flex size-8 shrink-0 items-center justify-center rounded-lg bg-emerald-500/12 text-emerald-600 ring-1 ring-emerald-500/20 dark:text-emerald-400">
                  <CircleDollarSign className="size-3.5" />
                </div>
              </div>
              <div className={`${usageStatValueClass} text-emerald-600 dark:text-emerald-400`}>
                {formatCostCardValue(rangeUserBilled)}
              </div>
              <div className="mt-auto flex flex-wrap items-center gap-x-2 gap-y-0.5 border-t border-border/45 pt-2 text-[11px] leading-snug text-muted-foreground tabular-nums">
                <span>{t('usage.accountCost')} {formatCostCardValue(rangeAccountBilled)}</span>
                <span>· {t('usage.cumulative')} {formatCostCardValue(cumulativeUserBilled)}</span>
              </div>
            </CardContent>
          </Card>

          <Card className="min-w-0 rounded-2xl border-border/75 bg-card py-0 shadow-2xs transition-colors hover:border-border">
            <CardContent className={usageStatCardContentClass}>
              <div className="flex items-center justify-between gap-2">
                <span className="truncate text-[11.5px] font-medium text-muted-foreground">RPM</span>
                <div className="flex size-8 shrink-0 items-center justify-center rounded-lg bg-violet-500/12 text-violet-600 ring-1 ring-violet-500/20 dark:text-violet-400">
                  <Clock className="size-3.5" />
                </div>
              </div>
              <div className={usageStatValueClass}>
                {Math.round(rpm).toLocaleString()}
              </div>
              <div className="mt-auto border-t border-border/45 pt-2 text-[11px] leading-snug text-muted-foreground">{t('usage.rpmDesc')}</div>
            </CardContent>
          </Card>

          <Card className="min-w-0 rounded-2xl border-border/75 bg-card py-0 shadow-2xs transition-colors hover:border-border">
            <CardContent className={usageStatCardContentClass}>
              <div className="flex items-center justify-between gap-2">
                <span className="truncate text-[11.5px] font-medium text-muted-foreground">TPM</span>
                <div className="flex size-8 shrink-0 items-center justify-center rounded-lg bg-amber-500/12 text-amber-600 ring-1 ring-amber-500/20 dark:text-amber-400">
                  <Zap className="size-3.5" />
                </div>
              </div>
              <div className={usageStatValueClass}>
                {formatTokens(tpm, showFullUsageNumbers)}
              </div>
              <div className="mt-auto border-t border-border/45 pt-2 text-[11px] leading-snug text-muted-foreground">{t('usage.tpmDesc')}</div>
            </CardContent>
          </Card>

          <Card className="min-w-0 rounded-2xl border-border/75 bg-card py-0 shadow-2xs transition-colors hover:border-border">
            <CardContent className={usageStatCardContentClass}>
              <div className="flex items-center justify-between gap-2">
                <span className="truncate text-[11.5px] font-medium text-muted-foreground">{t('usage.errorRateCard')}</span>
                <div className="flex size-8 shrink-0 items-center justify-center rounded-lg bg-rose-500/12 text-rose-600 ring-1 ring-rose-500/20 dark:text-rose-400">
                  <AlertTriangle className="size-3.5" />
                </div>
              </div>
              <div className={cn(usageStatValueClass, errorRate > 5 ? 'text-rose-600 dark:text-rose-400' : errorRate > 0 ? 'text-amber-600 dark:text-amber-400' : '')}>
                {errorRate.toFixed(1)}%
              </div>
              <div className="mt-auto border-t border-border/45 pt-2 text-[11px] leading-snug text-muted-foreground tabular-nums">{t('usage.avgLatencyInline', { value: Math.round(avgDurationMs) })}</div>
            </CardContent>
          </Card>
        </div>
        </div>
        </div>

        {showAnalysis && (
          <div className="space-y-5">
            <UsageInsightsDeck
              chartData={insightsChart}
              chartLoading={insightsChartLoading}
              usageStats={stats}
              modelStats={stats?.model_stats ?? []}
              endpointStats={endpointStats}
              apiKeyStats={apiKeyStats}
              bucketMinutes={insightsBucketMinutes}
              onSelectModel={(model) => toggleModelFilter(model)}
              onSelectEndpoint={(endpoint) => {
                setFilterEndpoint((curr) => (curr.length === 1 && curr[0] === endpoint ? USAGE_ENDPOINTS : [endpoint]))
                setPage(1)
              }}
              onSelectApiKey={(apiKeyId) => {
                const next = String(apiKeyId)
                setFilterApiKeyId((curr) => (curr === next ? '' : next))
                setPage(1)
              }}
            />
          <section className="usage-insights" aria-label={t('usage.usageAnalysis')}>
            {gatewayQuotaPlans.length > 0 && <QuotaRateTrendPanel plans={gatewayQuotaPlans} />}
            <ModelStatsPanel onRateSaved={refreshModelOverview} stats={currentModelOverview?.model_stats ?? []} quotaPlans={currentModelOverview?.quota_plans} showFullUsageNumbers={showFullUsageNumbers} />
            <FeatureStatsPanel stats={featureStats} totalRequests={rangeRequests} showFullUsageNumbers={showFullUsageNumbers} />
            <EndpointStatsPanel stats={endpointStats} totalRequests={rangeRequests} showFullUsageNumbers={showFullUsageNumbers} />
            <APIKeyStatsPanel stats={apiKeyStats} totalRequests={rangeRequests} showFullUsageNumbers={showFullUsageNumbers} />
          </section>
          </div>
        )}

        {/* Logs table */}
        <Card className="min-h-dvh rounded-2xl border-border/75 bg-card py-0 shadow-2xs">
          <CardContent className="p-5">
            <div className="mb-4 flex items-center justify-between gap-3 overflow-visible max-lg:flex-col max-lg:items-stretch max-lg:overflow-visible">
              <div className="flex min-w-0 flex-1 flex-wrap items-center gap-2.5 sm:gap-3">
                <div className="flex items-center gap-2">
                  <h3 className="shrink-0 whitespace-nowrap text-[15.5px] font-semibold tracking-tight text-foreground">{t('usage.requestLogs')}</h3>
                  <span className="inline-flex h-5.5 items-center rounded-full bg-muted/65 px-2.5 font-sans text-[11.5px] font-medium text-muted-foreground tabular-nums">
                    {logsLoading ? t('common.loading') : t('usage.recordsCount', { count: logsTotal })}
                  </span>
                </div>
                <div className="inline-flex max-w-full flex-wrap rounded-xl border border-border/70 bg-muted/40 p-0.5 shadow-2xs">
                  {USAGE_TIME_RANGE_OPTIONS.map((key) => {
                    const active = timeRange === key
                    return (
                      <button
                        key={key}
                        type="button"
                        aria-pressed={active}
                        onClick={() => {
                          setTimeRange(key)
                          setPage(1)
                          setShowCustomPopover(false)
                        }}
                        className={cn(
                          'whitespace-nowrap rounded-lg px-2.5 py-1 text-xs font-medium transition-all duration-150',
                          active
                            ? 'bg-background text-foreground shadow-2xs ring-1 ring-border/60'
                            : 'text-muted-foreground hover:bg-background/40 hover:text-foreground'
                        )}
                      >
                        {key === 'today' ? t('usage.today') : t(`dashboard.timeRange${key.toUpperCase()}`)}
                      </button>
                    )
                  })}
                  <button
                    ref={customChipRef}
                    type="button"
                    aria-expanded={showCustomPopover}
                    title={timeRange === 'custom' && customRange ? `${formatBeijingTime(customRange.start)} → ${formatBeijingTime(customRange.end)}` : t('usage.customRangeTitle')}
                    onClick={() => setShowCustomPopover((v) => !v)}
                    className={cn(
                      'inline-flex items-center gap-1.5 whitespace-nowrap rounded-lg px-2.5 py-1 text-xs font-medium tabular-nums transition-all duration-150',
                      timeRange === 'custom' || showCustomPopover
                        ? 'bg-background text-foreground shadow-2xs ring-1 ring-border/60'
                        : 'text-muted-foreground hover:bg-background/40 hover:text-foreground'
                    )}
                  >
                    <CalendarDays className={cn('size-3.5', (timeRange === 'custom' || showCustomPopover) && 'text-primary')} />
                    {timeRange === 'custom' && customRange
                      ? (formatCustomRangeChipLabel(customRange) || t('usage.customRangeChipApplied'))
                      : t('usage.customRange')}
                  </button>
                </div>
                {showCustomPopover && (
                  <UsageDateRangePopover
                    anchorRef={customChipRef}
                    initial={customRange}
                    maxDays={CUSTOM_RANGE_MAX_DAYS}
                    onCancel={() => setShowCustomPopover(false)}
                    onApply={(range) => {
                      setCustomRange(range)
                      setTimeRange('custom')
                      setPage(1)
                      setShowCustomPopover(false)
                    }}
                  />
                )}
              </div>
              <div className="flex flex-wrap items-center gap-2">
                {runningCount > 0 && (
                  <span role="status" className="truncate font-medium text-sky-700 dark:text-sky-300" title={t('usage.runningCount', { count: runningCount })}>
                    {t('usage.runningCount', { count: runningCount })}
                  </span>
                )}
                <Button
                  variant="outline"
                  size="sm"
                  className="h-8 rounded-lg"
                  disabled={logsLoading}
                  title={t('common.refresh')}
                  aria-label={t('common.refresh')}
                  onClick={() => {
                    void reloadSilently()
                    void loadLogs()
                  }}
                >
                  <RefreshCw className={cn('size-3.5', logsLoading && 'animate-spin')} />
                  {t('common.refresh')}
                </Button>
                <Button
                  variant="outline"
                  size="sm"
                  disabled={clearing || logsLoading || logsTotal === 0}
                  onClick={async () => {
                    const scope = buildLogFilterParams()
                    setClearing(true)
                    try {
                      const preview = await api.previewUsageCleanup(scope)
                      if (!preview.count) {
                        showToast(t('usage.emptyCleanup'))
                        return
                      }
                      const filters = Array.from(buildUsageLogSearchParams(scope))
                        .filter(([key]) => key !== 'start' && key !== 'end')
                      const confirmed = await confirm({
                        title: t('usage.cleanupCount', { count: preview.count }),
                        description: (
                          <span className="grid gap-2 text-left">
                            <span>{formatBeijingTime(scope.start)} – {formatBeijingTime(scope.end)}</span>
                            {filters.length > 0 && (
                              <span className="flex max-h-40 flex-wrap gap-1 overflow-auto">
                                {filters.map(([key, value]) => (
                                  <span key={key} className="break-all rounded bg-muted px-1.5 py-1 font-mono text-xs">{key} = {value}</span>
                                ))}
                              </span>
                            )}
                            <span>{t('usage.cleanupImpact')}</span>
                          </span>
                        ),
                        confirmText: t('usage.cleanupSelected'),
                        tone: 'destructive',
                        confirmVariant: 'destructive',
                      })
                      if (!confirmed) return
                      const result = await api.cleanupUsageLogs(scope, preview.fingerprint)
                      showToast(t('usage.cleanupDone', { count: result.deleted }))
                      setPage(1)
                      void reload()
                      void loadLogs()
                    } catch {
                      showToast(t('usage.cleanupFailed'), 'error')
                    } finally {
                      setClearing(false)
                    }
                  }}
                >
                  {t('usage.cleanupSelected')}
                </Button>
                <Button
                  variant="outline"
                  size="sm"
                  className="h-8 rounded-lg border-destructive/25 text-destructive hover:bg-destructive/10 hover:text-destructive"
                  disabled={clearing || logs.length === 0}
                  onClick={async () => {
                    const confirmed = await confirm({
                      title: t('usage.clearLogsTitle'),
                      description: t('usage.clearLogsDesc'),
                      confirmText: t('usage.clearLogsConfirm'),
                      tone: 'destructive',
                      confirmVariant: 'destructive',
                    })
                    if (!confirmed) return
                    setClearing(true)
                    try {
                      await api.clearUsageLogs()
                      showToast(t('usage.clearLogsSuccess'))
                      setPage(1)
                      void reload()
                      void loadLogs()
                    } catch {
                      showToast(t('usage.clearLogsFailed'), 'error')
                    } finally {
                      setClearing(false)
                    }
                  }}
                >
                  {clearing ? t('usage.clearingLogs') : t('usage.clearAllLogs')}
                </Button>
              </div>
            </div>

            {/* 状态快速筛选（紧凑分段胶囊条） */}
            <div className="mb-3 flex flex-wrap items-center gap-2">
              <div className="inline-flex max-w-full flex-wrap items-center gap-0.5 rounded-xl border border-border/65 bg-muted/35 p-1">
                {statusFilterOptions.map((option) => {
                  const active = filterStatus === option.value
                  return (
                    <button
                      key={option.value || 'all'}
                      type="button"
                      onClick={() => { setFilterStatus(option.value); setPage(1) }}
                      className={cn(
                        'h-7 rounded-lg px-2.5 text-xs font-medium transition-all duration-150',
                        active
                          ? 'bg-background text-foreground shadow-2xs ring-1 ring-border/65'
                          : 'text-muted-foreground hover:bg-background/50 hover:text-foreground',
                        !active && option.tone,
                      )}
                    >
                      {option.label}
                    </button>
                  )
                })}
              </div>
              {filterStatus && !statusFilterOptions.some((option) => option.value === filterStatus) ? (
                <button
                  type="button"
                  onClick={() => { setFilterStatus(''); setPage(1) }}
                  className="inline-flex h-8 items-center gap-1 rounded-lg border border-primary/30 bg-primary/8 px-2.5 text-xs font-medium text-primary transition-colors hover:bg-primary/14"
                  title={t('usage.clearStatusFilter')}
                >
                  HTTP {filterStatus}
                  <X className="size-3.5" />
                </button>
              ) : null}
            </div>

            {/* 主筛选栏 */}
            <div className="mb-4 overflow-visible rounded-xl border border-border/65 bg-muted/25 p-2.5">
              <div className="flex flex-wrap items-center gap-2 max-lg:gap-1.5">
                <div className="relative min-w-60 flex-1 max-sm:w-full">
                  <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
                  <Input
                    className="h-8 rounded-lg pl-8 text-[13px]"
                    placeholder={t('usage.searchLogs')}
                    value={searchInput}
                    onChange={(e: React.ChangeEvent<HTMLInputElement>) => handleSearchChange(e.target.value)}
                  />
                </div>

                <Select
                  className="w-full min-w-0 sm:w-40 shrink-0"
                  compact
                  value={filterModel}
                  onValueChange={(value) => { setFilterModel(value); setPage(1) }}
                  placeholder={t('usage.allModels')}
                  options={[
                    { label: t('usage.allModels'), value: '' },
                    ...modelFilterOptions.map((model) => ({ label: model, value: model })),
                  ]}
                />

                {showAPIKeyFilter ? (
                  <Select
                    className="w-full min-w-0 sm:w-52 shrink-0"
                    compact
                    value={filterApiKeyId}
                    onValueChange={(value) => { setFilterApiKeyId(value); setPage(1) }}
                    placeholder={t('usage.allApiKeys')}
                    options={apiKeyOptions}
                  />
                ) : null}

                <button
                  type="button"
                  onClick={() => setShowAdvancedFilters((current) => !current)}
                  aria-expanded={showAdvancedFilters}
                  className={cn(
                    'inline-flex h-8 shrink-0 items-center justify-center gap-1.5 rounded-lg border px-2.5 text-[13px] font-medium transition-colors max-sm:w-full',
                    showAdvancedFilters || advancedFilterCount > 0
                      ? 'border-primary/30 bg-primary/8 text-primary'
                      : 'border-border bg-background text-muted-foreground hover:bg-muted/50 hover:text-foreground',
                  )}
                >
                  <SlidersHorizontal className="size-3.5" />
                  {t('usage.moreFilters')}
                  <span
                    aria-hidden={advancedFilterCount === 0}
                    className={cn('size-4 rounded-full bg-primary text-center text-[10px] font-semibold leading-4 text-primary-foreground', advancedFilterCount === 0 && 'invisible')}
                  >
                    {advancedFilterCount}
                  </span>
                  <ChevronDown className={cn('size-3.5 transition-transform', showAdvancedFilters && 'rotate-180')} />
                </button>

                <button
                  type="button"
                  disabled={!hasActiveFilters}
                  onClick={resetLogFilters}
                  className="inline-flex h-8 shrink-0 items-center gap-1 rounded-lg border border-border bg-background px-2.5 text-[13px] text-muted-foreground transition-colors hover:bg-muted/50 hover:text-foreground disabled:opacity-50"
                >
                  <X className="size-3.5" />
                  {t('usage.clearFilters')}
                </button>

                <div className="ml-auto shrink-0">
                  <ColumnSettingsMenu
                    columnOrder={configurableColumnOrder}
                    columns={visibleColumns}
                    labels={usageColumnLabels}
                    onToggle={(key) => setVisibleColumns((current) => ({ ...current, [key]: !current[key] }))}
                    onReset={() => {
                      setVisibleColumns({ ...DEFAULT_USAGE_VISIBLE_COLUMNS })
                      setColumnOrder(DEFAULT_USAGE_COLUMN_ORDER)
                      setSelectedColumn(null)
                    }}
                    title={t('accounts.columnSettings')}
                    resetTitle={t('accounts.columnReset')}
                  />
                </div>
              </div>

              {filterAccountId ? (
                <button
                  type="button"
                  onClick={() => { setFilterAccountId(''); setFilterAccountLabel(''); setPage(1) }}
                  className="mt-2 inline-flex h-8 items-center gap-1 rounded-lg border border-primary/30 bg-primary/10 px-2.5 text-[13px] font-medium text-primary transition-colors hover:bg-primary/15"
                  title={t('usage.accountIdFilterTitle', { id: filterAccountId })}
                >
                  {filterAccountLabel
                    ? t('usage.accountFilter', { account: filterAccountLabel })
                    : t('usage.accountIdFilter', { id: filterAccountId })}
                  <X className="size-3.5" />
                </button>
              ) : null}

              {showAdvancedFilters ? (
                <div className="mt-3 grid grid-cols-1 gap-2 border-t border-border/70 pt-3 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-6">
                  <UsageFilterMultiSelect
                    label={t('usage.tableEndpoint')}
                    values={filterEndpoint}
                    active={advancedFilterActive.endpoint}
                    onChange={(values) => { setFilterEndpoint(values); setPage(1) }}
                    options={USAGE_ENDPOINTS.map((value) => ({
                      value,
                      label: value === LOCAL_CODEX_USAGE_ENDPOINT ? t('usage.localCodexReport') : value,
                    }))}
                  />
                  <UsageFilterMultiSelect
                    label={t('usage.tableType')}
                    values={filterType}
                    active={advancedFilterActive.type}
                    onChange={(values) => { setFilterType(values); setPage(1) }}
                    options={[
                      { label: t('usage.streamCall'), value: 'stream' },
                      { label: t('usage.nonStreamCall'), value: 'sync' },
                      { label: t('usage.localCodexReport'), value: 'local-report' },
                      { label: t('usage.compactionTrigger'), value: 'compact' },
                      { label: t('usage.compactionHistory'), value: 'history' },
                      { label: t('usage.toolCall'), value: TOOL_CALL_USAGE_TYPE },
                      { label: '图像生成', value: IMAGE_GENERATION_USAGE_TYPE },
                    ]}
                  />
                  <UsageFilterMultiSelect
                    label={t('usage.filterErrorKind')}
                    values={filterErrorKind}
                    active={advancedFilterActive.error}
                    onChange={(values) => { setFilterErrorKind(values); setPage(1) }}
                    options={USAGE_ERROR_KINDS.map((value) => ({ label: value, value }))}
                  />
                  <UsageFilterMultiSelect
                    label={t('usage.filterAttempt')}
                    values={filterRetry}
                    active={advancedFilterActive.retry}
                    onChange={(values) => { setFilterRetry(values); setPage(1) }}
                    options={[
                      { label: t('usage.initialRequests'), value: 'false' },
                      { label: t('usage.retryRequests'), value: 'true' },
                    ]}
                  />
                  <UsageFilterMultiSelect
                    label={t('usage.filterTransport')}
                    values={filterTransport}
                    active={advancedFilterActive.transport}
                    onChange={(values) => { setFilterTransport(values); setPage(1) }}
                    options={[
                      { label: 'HTTP', value: 'http' },
                      { label: 'WebSocket', value: 'ws' },
                    ]}
                  />
                  {showFastFilter && (
                    <UsageFilterMultiSelect
                      label={t('usage.filterSpeed')}
                      values={filterFast}
                      active={advancedFilterActive.fast}
                      onChange={(values) => { setFilterFast(values); setPage(1) }}
                      options={[
                        { label: t('usage.billingTierStandard'), value: 'false' },
                        { label: 'Fast', value: 'true' },
                      ]}
                    />
                  )}
                  <UsageFilterMultiSelect
                    label="Ultra"
                    values={filterUltra}
                    active={advancedFilterActive.ultra}
                    onChange={(values) => { setFilterUltra(values); setPage(1) }}
                    options={[
                      { label: t('usage.filterNonUltra'), value: 'false' },
                      { label: 'Ultra', value: 'true' },
                    ]}
                  />
                  {showUpstreamModelMismatch && (
                    <UsageFilterMultiSelect
                      label={t('usage.filterModelMatchStatus')}
                      values={filterModelMismatch}
                      active={advancedFilterActive.mismatch}
                      onChange={(values) => { setFilterModelMismatch(values); setPage(1) }}
                      options={[
                        { label: t('usage.filterModelMatch'), value: 'false' },
                        { label: t('usage.filterModelMismatch'), value: 'true' },
                      ]}
                    />
                  )}
                </div>
              ) : null}
            </div>

            {/* 错误摘要放在筛选控件下方，数据刷新时保留已显示的快捷按钮 */}
            {hasShownErrorSummary ? (
              <div className="mb-3 grid grid-cols-2 gap-2 sm:grid-cols-4 xl:grid-cols-7">
                {[
                  { label: t('usage.errorTotal'), value: errorSummary?.total_errors, status: 'error' as UsageStatusFilter },
                  { label: '4xx', value: errorSummary?.status_4xx, status: '4xx' as UsageStatusFilter },
                  { label: '5xx', value: errorSummary?.status_5xx, status: '5xx' as UsageStatusFilter },
                  { label: '401', value: errorSummary?.unauthorized, status: '401' as UsageStatusFilter },
                  { label: '429', value: errorSummary?.rate_limited, status: '429' as UsageStatusFilter },
                  { label: '499', value: errorSummary?.canceled, status: '499' as UsageStatusFilter },
                  { label: t('usage.retryRequests'), value: errorSummary?.retry_attempts, retry: 'true' },
                ].map((item) => (
                  <button
                    key={item.label}
                    type="button"
                    onClick={() => {
                      if (item.status) setFilterStatus(item.status)
                      if (item.retry) {
                        setFilterRetry([item.retry])
                        setFilterStatus('error')
                      }
                      setPage(1)
                    }}
                    className="flex min-w-0 items-center justify-between gap-2 rounded-lg border border-border/80 bg-muted/25 px-3 py-2 text-left transition-colors hover:border-primary/30 hover:bg-primary/5"
                  >
                    <span className="truncate text-[11px] font-medium text-muted-foreground">{item.label}</span>
                    <span className="font-geist-mono text-[13px] font-semibold tabular-nums text-foreground">
                      {item.value?.toLocaleString() ?? '—'}
                    </span>
                  </button>
                ))}
              </div>
            ) : null}

            <StateShell
              variant="section"
              isEmpty={logs.length === 0}
              emptyTitle={t('usage.emptyTitle')}
              emptyDescription={hasActiveFilters ? t('usage.emptyFilteredDesc') : t('usage.emptyDesc')}
            >
              {/* 手机日志卡片：显式单列避免长 UA / 模型名撑宽隐式 Grid 列。 */}
              <TooltipProvider>
              <div className="grid grid-cols-1 gap-3 lg:hidden">
                {logs.map((log: UsageLog) => {
                  const hasDetails = visibleColumns.account || visibleColumns.apiKey || visibleColumns.clientIp || visibleColumns.endpoint || visibleColumns.userAgent
                  const hasMetrics = visibleColumns.token || visibleColumns.cached || visibleColumns.timing || visibleColumns.tokensPerSec || visibleColumns.cost
                  return (
                    <AnimatedUsageLog key={logRowKeys.get(log.id)} log={log}>{(log) => <div
                      key={logRowKeys.get(log.id)}
                      className={cn("min-w-0 rounded-xl border border-border bg-background/70 p-3.5 shadow-sm", insertedLogKeys.has(logRowKeys.get(log.id)!) && 'usage-log-insert')}
                      data-request-state={log.request_state || 'completed'}
                    >
                      {/* flex-wrap + nowrap 时间：徽标再多也只会把时间挤到下一行，不会挤出视口（issue #522） */}
                      <div className="flex flex-wrap items-start justify-between gap-2">
                        <div className="flex min-w-0 max-w-full flex-wrap items-center gap-1.5">
                          {visibleColumns.status && (
                            <button
                              type="button"
                              disabled={log.request_state === 'running'}
                              onClick={() => { setFilterStatus(String(log.status_code) as UsageStatusFilter); setPage(1) }}
                              className="rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                              title={isLocalCodexReport(log) && log.status_code === 200
                                ? t('usage.localCompletedStatus')
                                : t('usage.filterByStatus', { status: log.status_code })}
                            >
                              <StatusCodeBadge log={log} />
                            </button>
                          )}
                          <UsageConversation log={log} />
                          {log.upstream_error_kind === 'cyber_policy' ? <CyberPolicyDetailButton log={log} /> : null}
                          {visibleColumns.type && !isLocalCodexReport(log) && log.via_websocket ? (
                            <Badge
                              variant="outline"
                              className="border-transparent bg-cyan-500/12 text-[11px] font-semibold uppercase text-cyan-600 dark:bg-cyan-500/20 dark:text-cyan-400"
                            >
                              ws
                            </Badge>
                          ) : null}
                          {visibleColumns.model && (
                            <button
                              type="button"
                              className={cn(
                                'inline-flex h-[24px] max-w-full items-center gap-1.5 rounded-full border border-border/75 bg-background/95 px-2.5 text-left font-sans text-[12px] font-medium tracking-[-0.01em] text-foreground shadow-[0_1px_1px_rgba(15,23,42,0.04)] transition-all hover:border-primary/40 hover:bg-primary/[0.04] hover:text-primary focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring dark:border-border/80 dark:bg-muted/35',
                                log.ultra && 'usage-ultra-model',
                                filterModel === log.model && 'border-primary/45 bg-primary/10 text-primary ring-1 ring-primary/15',
                              )}
                              title={usageRequestedModelTitle(
                                log,
                                t('usage.ultraModeHint'),
                                t('usage.filterByModelHint', { model: log.model || '-' }),
                              )}
                              onClick={() => toggleModelFilter(log.model)}
                            >
                              {(log.channel === 'codex' || log.channel === 'grok' || log.channel === 'antigravity' || log.channel === 'claude' || log.channel === 'kiro' || log.channel === 'opencode') && (
                                <ChannelLogo
                                  channel={log.channel}
                                  size={13}
                                  className="shrink-0"
                                  title={log.channel === 'grok' ? 'Grok' : log.channel === 'antigravity' ? 'Antigravity' : log.channel === 'claude' ? 'Claude' : log.channel === 'kiro' ? 'Kiro' : log.channel === 'opencode' ? 'OpenCode' : 'Codex'}
                                />
                              )}
                              <UsageModelLabel log={log} />
                            </button>
                          )}
                          <UsageReasoningEffort log={log} />
                          {isImageUsageLog(log) && <ImageUsageBadge log={log} />}
                          {visibleColumns.type && !isLocalCodexReport(log) && isFastTier(log.billing_service_tier || log.service_tier) ? (
                            <Badge
                              variant="outline"
                              className="gap-0.5 border-transparent bg-blue-500/12 text-[11px] font-semibold text-blue-600 dark:bg-blue-500/20 dark:text-blue-400"
                            >
                              <Zap className="size-3" />
                              {formatServiceTierLabel(t, log.billing_service_tier || log.service_tier)}
                            </Badge>
                          ) : null}
                          {visibleColumns.type && <UsageDaybreakBadge program={log.daybreak_program} />}
                          <CompactionBadges
                            compact={log.compact}
                            hasCompactionHistory={log.has_compaction_history}
                          />
                          <InternalRequestBadge log={log} />
                          {showUpstreamModelMismatch && log.upstream_model_mismatch === true && (
                            <UpstreamResponseModelBadge log={log} />
                          )}
                        </div>
                        {visibleColumns.time && (
                          <div className="shrink-0 whitespace-nowrap text-right text-[11px] tabular-nums text-muted-foreground">
                            {formatBeijingTime(log.created_at)}
                          </div>
                        )}
                      </div>

                      {visibleColumns.type && (
                        <div data-usage-request-types className="mt-2 flex min-w-0 flex-wrap items-center gap-1.5">
                          <span className="text-[11px] text-muted-foreground">{t('usage.tableType')}</span>
                          <UsageRequestTypeBadges log={log} />
                        </div>
                      )}
                      {visibleColumns.error && <UsageErrorSummaryCell log={log} mobile />}

                      {hasDetails && (
                        <div className="mt-2.5 space-y-1 text-xs text-muted-foreground">
                          {visibleColumns.account && (
                            <div className="truncate" title={formatUsageAccountTitle(log)}>
                              <span className="font-semibold text-foreground/80">{t('usage.tableAccount')}: </span>
                              {log.account_id > 0 ? (
                                <button
                                  type="button"
                                  className={`${usageClickableFilterClass} ${filterAccountId === String(log.account_id) ? 'text-primary' : ''}`}
                                  title={t('usage.filterByAccountHint', { account: formatUsageAccountTitle(log) })}
                                  onClick={() => toggleAccountFilter(log)}
                                >
                                  {formatUsageAccountLabel(log)}
                                </button>
                              ) : formatUsageAccountLabel(log)}
                            </div>
                          )}
                          {visibleColumns.apiKey && (
                            <div className="truncate font-mono" title={formatUsageAPIKeyLabel(log.api_key_name, log.api_key_masked) || t('usage.unknownApiKey')}>
                              <span className="font-sans font-semibold text-foreground/80">{t('usage.tableApiKey')}: </span>
                              {formatUsageAPIKeyLabel(log.api_key_name, log.api_key_masked) || t('usage.unknownApiKey')}
                            </div>
                          )}
                          {visibleColumns.clientIp && (
                            <div title={log.client_ip || '-'}>
                              <div className="truncate font-mono">
                                <span className="font-sans font-semibold text-foreground/80">{t('usage.tableClientIP')}: </span>
                                {log.client_ip || '-'}
                              </div>
                              {log.client_ip_location && (
                                <div className="mt-0.5 font-sans text-[11px] text-muted-foreground/80">
                                  {log.client_ip_location}
                                </div>
                              )}
                            </div>
                          )}
                          {visibleColumns.endpoint && (
                            <div className="truncate font-mono">
                              <span className="font-sans font-semibold text-foreground/80">{t('usage.tableEndpoint')}: </span>
                              <UsageEndpointText value={log.inbound_endpoint || log.endpoint || '-'} />
                            </div>
                          )}
                          {visibleColumns.userAgent && (
                            <div className="border-t border-border/60 pt-2">
                              <UserAgentCell log={log} mobile />
                            </div>
                          )}
                        </div>
                      )}

                      {hasMetrics && (
                        <div className="mt-3 grid grid-cols-1 gap-2 text-xs sm:grid-cols-2">
                          {visibleColumns.token && (
                            <div className="rounded-lg border border-border/70 bg-card/60 px-2.5 py-2">
                              <div className="text-[11px] font-semibold text-muted-foreground">{t('usage.tableToken')}</div>
                              <div className="mt-1 inline-flex items-center gap-1.5 font-sans text-[12.5px] font-medium tabular-nums">
                                {log.status_code < 400 && (log.input_tokens > 0 || log.output_tokens > 0) ? (
                                  <>
                                    <UsageInputTokenCount log={log} />
                                    <span aria-hidden="true" className="h-3 w-px bg-border/80" />
                                    <span className="text-emerald-600 dark:text-emerald-400">↑{formatTokens(log.output_tokens, true)}</span>
                                  </>
                                ) : (
                                  <span className="text-muted-foreground/50">—</span>
                                )}
                              </div>
                            </div>
                          )}
                          {visibleColumns.cached && (
                            <div className="rounded-lg border border-border/70 bg-card/60 px-2.5 py-2">
                              <div className="text-[11px] font-semibold text-muted-foreground">{t('usage.tableCached')}</div>
                              <div className="mt-1.5">
                                <UsageCacheCell log={log} align="start" />
                              </div>
                            </div>
                          )}
                          {visibleColumns.timing && (
                            <div className="rounded-lg border border-border/70 bg-card/60 px-2.5 py-2">
                              <div
                                className="text-[11px] font-semibold text-muted-foreground"
                                title={t('usage.tableTimingHint')}
                              >
                                {t('usage.tableTiming')}
                              </div>
                              <div className="mt-1.5">
                                <UsageTiming log={log} />
                              </div>
                            </div>
                          )}
                          {visibleColumns.tokensPerSec && (
                            <div className="rounded-lg border border-border/70 bg-card/60 px-2.5 py-2">
                              <div
                                className="text-[11px] font-semibold text-muted-foreground"
                                title={t('usage.tableTokensPerSecHint')}
                              >
                                {t('usage.tableTokensPerSec')}
                              </div>
                              <div className="mt-1">
                                <UsageTokensPerSec log={log} />
                              </div>
                            </div>
                          )}
                          {visibleColumns.cost && (
                            <div className="rounded-lg border border-border/70 bg-card/60 px-2.5 py-2">
                              <div className="text-[11px] font-semibold text-muted-foreground">{t('usage.tableCost')}</div>
                              <div className="mt-1">
                                <UsageCostCell log={log} usdPerPercent={quotaRateForLog(log)} />
                              </div>
                            </div>
                          )}
                        </div>
                      )}
                    </div>}</AnimatedUsageLog>
                  )
                })}
              </div>
              </TooltipProvider>

              {/* Desktop table — denser py so multi-badge columns don't leave empty vertical air */}
              <div className="data-table-shell usage-logs-table hidden lg:block">
                <TooltipProvider>
                <Table>
                  <TableHeader>
                    <TableRow>
                      {displayedColumns.map((column, index) => {
                        const label = column === 'conversation' ? t('usage.tableConversation') : usageColumnLabels[column]
                        const hint = USAGE_COLUMN_HINTS[column]
                        const rightAligned = RIGHT_ALIGNED_USAGE_COLUMNS.has(column)
                        const source = draggedColumn.current
                        const showInsertion = source && dropColumn === column
                        const insertAfter = source && displayedColumns.indexOf(source) < index
                        return (
                          <TableHead
                            key={column}
                            scope="col"
                            data-usage-column={column}
                            className={cn(usageTableHeadClass, rightAligned && 'text-right')}
                            onDragOver={(event) => {
                              if (!draggedColumn.current) return
                              event.preventDefault()
                              event.dataTransfer.dropEffect = 'move'
                              setDropColumn(draggedColumn.current === column ? null : column)
                            }}
                            onDrop={(event) => {
                              if (!draggedColumn.current) return
                              event.preventDefault()
                              moveUsageColumn(draggedColumn.current, column)
                              clearColumnDrag()
                            }}
                          >
                            <span className="inline-flex items-center gap-1 align-middle">
                              <button
                                type="button"
                                draggable
                                aria-label={t('usage.moveColumn', { column: label })}
                                aria-pressed={selectedColumn === column}
                                title={t('usage.moveColumnHint')}
                                className="inline-flex size-6 shrink-0 cursor-grab items-center justify-center rounded hover:bg-muted hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring active:cursor-grabbing aria-pressed:bg-primary/10 aria-pressed:text-primary"
                                onDragStart={(event) => {
                                  draggedColumn.current = column
                                  setSelectedColumn(null)
                                  event.dataTransfer.effectAllowed = 'move'
                                  event.dataTransfer.setData('text/plain', label)
                                }}
                                onDragEnd={clearColumnDrag}
                                onClick={() => {
                                  if (selectedColumn) {
                                    moveUsageColumn(selectedColumn, column)
                                    setSelectedColumn(null)
                                  } else {
                                    setSelectedColumn(column)
                                  }
                                }}
                                onKeyDown={(event) => {
                                  if (event.key === 'Escape') setSelectedColumn(null)
                                  if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return
                                  event.preventDefault()
                                  const target = displayedColumns[index + (event.key === 'ArrowLeft' ? -1 : 1)]
                                  if (target) {
                                    columnHandleToFocus.current = event.currentTarget
                                    moveUsageColumn(column, target)
                                    setSelectedColumn(null)
                                  }
                                }}
                              >
                                <GripVertical aria-hidden="true" className="size-3.5" />
                              </button>
                              <span title={hint ? t(hint) : undefined} className={hint && 'cursor-help underline decoration-dotted underline-offset-2'}>{label}</span>
                            </span>
                            {showInsertion && <span aria-hidden="true" className={cn('pointer-events-none absolute inset-y-1 w-0.5 rounded-full bg-primary', insertAfter ? 'right-0' : 'left-0')} />}
                          </TableHead>
                        )
                      })}
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {logs.map((log) => {
                      const rowKey = logRowKeys.get(log.id)!
                      return (
                        <AnimatedUsageLog key={rowKey} log={log}>{(log) => {
                          const cells: Record<UsageTableField, ReactNode> = {
                            status: <TableCell>
                              <div className="flex items-center gap-1.5">
                                <button
                                  type="button"
                                  disabled={log.request_state === 'running'}
                                  onClick={() => { setFilterStatus(String(log.status_code) as UsageStatusFilter); setPage(1) }}
                                  className="rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                                  title={isLocalCodexReport(log) && log.status_code === 200
                                    ? t('usage.localCompletedStatus')
                                    : t('usage.filterByStatus', { status: log.status_code })}
                                >
                                  <StatusCodeBadge log={log} />
                                </button>
                                {log.upstream_error_kind === 'cyber_policy' ? <CyberPolicyDetailButton log={log} /> : null}
                              </div>
                            </TableCell>,
                            model: <TableCell className="min-w-36">
                              <div className="flex flex-col items-start gap-1.5">
                                {!isLocalCodexReport(log) && log.via_websocket && (
                                  <Badge
                                    variant="outline"
                                    title="WebSocket"
                                    className="text-[11px] font-semibold uppercase border-transparent bg-cyan-500/12 text-cyan-600 dark:bg-cyan-500/20 dark:text-cyan-400"
                                  >
                                    ws
                                  </Badge>
                                )}
                                <Badge
                                  variant="outline"
                                  className={`${usageTableBadgeClass} ${usageClickableFilterClass} max-w-64 whitespace-nowrap ${log.ultra ? 'usage-ultra-model' : ''} ${filterModel === log.model ? 'border-primary/50 text-primary' : ''}`}
                                  role="button"
                                  tabIndex={0}
                                  title={usageRequestedModelTitle(
                                    log,
                                    t('usage.ultraModeHint'),
                                    t('usage.filterByModelHint', { model: log.model || '-' }),
                                  )}
                                  onClick={() => toggleModelFilter(log.model)}
                                  onKeyDown={(e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); toggleModelFilter(log.model) } }}
                                >
                                  {(log.channel === 'codex' || log.channel === 'grok' || log.channel === 'antigravity' || log.channel === 'claude' || log.channel === 'kiro' || log.channel === 'opencode') && (
                                    <ChannelLogo
                                      channel={log.channel}
                                      size={13}
                                      className="mr-1"
                                      title={log.channel === 'grok' ? 'Grok' : log.channel === 'antigravity' ? 'Antigravity' : log.channel === 'claude' ? 'Claude' : log.channel === 'kiro' ? 'Kiro' : log.channel === 'opencode' ? 'OpenCode' : 'Codex'}
                                    />
                                  )}
                                  <UsageModelLabel log={log} singleLine />
                                </Badge>
                                <UsageReasoningEffort log={log} />
                                {isImageUsageLog(log) && (
                                  <ImageUsageBadge log={log} />
                                )}
                                {!isLocalCodexReport(log) && isFastTier(log.billing_service_tier || log.service_tier) && (
                                  <Badge
                                    variant="outline"
                                    className="text-[11px] font-semibold gap-0.5 border-transparent bg-blue-500/12 text-blue-600 dark:bg-blue-500/20 dark:text-blue-400"
                                    title={`${t('usage.billingTier')}: ${formatServiceTierLabel(t, log.billing_service_tier || log.service_tier)}`}
                                  >
                                    <Zap className="size-3" />
                                    {formatServiceTierLabel(t, log.billing_service_tier || log.service_tier)}
                                  </Badge>
                                )}
                                {showUpstreamModelMismatch && log.upstream_model_mismatch === true && (
                                  <UpstreamResponseModelBadge log={log} />
                                )}
                              </div>
                            </TableCell>,
                            account: <TableCell className={`${usageTableTextClass} text-muted-foreground`}>
                              {log.account_id > 0 ? (
                                <button
                                  type="button"
                                  className={`block max-w-[180px] truncate whitespace-nowrap text-left ${usageClickableFilterClass} ${filterAccountId === String(log.account_id) ? 'text-primary' : ''}`}
                                  title={t('usage.filterByAccountHint', { account: formatUsageAccountTitle(log) })}
                                  onClick={() => toggleAccountFilter(log)}
                                >
                                  {formatUsageAccountLabel(log)}
                                </button>
                              ) : (
                                <span className="block max-w-[180px] truncate whitespace-nowrap" title={formatUsageAccountTitle(log)}>
                                  {formatUsageAccountLabel(log)}
                                </span>
                              )}
                            </TableCell>,
                            apiKey: <TableCell className={`${usageTableTextClass} text-muted-foreground`}>
                              <span className="block max-w-[180px] truncate whitespace-nowrap font-mono text-[12px]" title={formatUsageAPIKeyLabel(log.api_key_name, log.api_key_masked) || t('usage.unknownApiKey')}>
                                {formatUsageAPIKeyLabel(log.api_key_name, log.api_key_masked) || t('usage.unknownApiKey')}
                              </span>
                            </TableCell>,
                            clientIp: <TableCell className={`${usageTableMonoClass} text-muted-foreground whitespace-nowrap`}>
                              <span title={log.client_ip || '-'}>
                                {log.client_ip || '-'}
                              </span>
                              {log.client_ip_location && (
                                <span className="mt-0.5 block font-sans text-[11px] text-muted-foreground/80">{log.client_ip_location}</span>
                              )}
                            </TableCell>,
                            userAgent: <TableCell>
                              <UserAgentCell log={log} />
                            </TableCell>,
                            endpoint: <TableCell>
                              <div
                                className={`${usageTableMonoClass} leading-relaxed`}
                                // 中转/Grok 账号的完整上游 URL 收进 tooltip，列内只显示入站端点
                                title={
                                  log.upstream_endpoint && log.upstream_endpoint !== log.inbound_endpoint
                                    ? `→ ${log.upstream_endpoint}`
                                    : undefined
                                }
                              >
                                <UsageEndpointText value={log.inbound_endpoint || log.endpoint || '-'} />
                              </div>
                            </TableCell>,
                            type: <TableCell data-usage-request-types>
                              <div className="flex flex-col items-start gap-1.5">
                                <UsageRequestTypeBadges log={log} />
                                <UsageDaybreakBadge program={log.daybreak_program} />
                                <CompactionBadges
                                  compact={log.compact}
                                  hasCompactionHistory={log.has_compaction_history}
                                />
                                <InternalRequestBadge log={log} />
                              </div>
                            </TableCell>,
                            token: <TableCell className="text-right">
                              {log.status_code < 400 && (log.input_tokens > 0 || log.output_tokens > 0) ? (
                                <div className={`${usageTableMonoClass} whitespace-nowrap leading-relaxed`}>
                                  <UsageInputTokenCount log={log} />
                                  <span className="mx-1 text-border">|</span>
                                  <span className="text-emerald-500">↑{formatTokens(log.output_tokens, true)}</span>
                                  {(log.reasoning_tokens > 0 || log.request_state === 'running') && (
                                    <>
                                      <span className="mx-1 text-border">|</span>
                                      <span className="text-amber-500 inline-flex items-center gap-0.5"><Brain className="size-3.5 inline" />{log.request_state === 'running' && !log.reasoning_tokens_known ? '—' : formatTokens(log.reasoning_tokens, true)}</span>
                                    </>
                                  )}
                                </div>
                              ) : (
                                <span className={`${usageTableMonoClass} text-muted-foreground/50`}>-</span>
                              )}
                            </TableCell>,
                            cached: <TableCell className="text-right">
                              <UsageCacheCell log={log} />
                            </TableCell>,
                            wsAcquire: <TableCell className="text-right">
                              {(log.ws_acquire_ms ?? 0) > 0 ? (
                                <span
                                  className={`${usageTableMonoClass} ${(log.ws_acquire_ms as number) > 5000 ? 'text-red-500' : (log.ws_acquire_ms as number) > 1000 ? 'text-amber-500' : 'text-muted-foreground'}`}
                                  title={t('usage.wsAcquireTooltip')}
                                >
                                  {(log.ws_acquire_ms as number) > 1000 ? `${((log.ws_acquire_ms as number) / 1000).toFixed(1)}s` : `${log.ws_acquire_ms}ms`}
                                </span>
                              ) : <span className={`${usageTableMonoClass} text-muted-foreground/50`}>-</span>}
                            </TableCell>,
                            timing: <TableCell className="text-right">
                              <UsageTiming log={log} />
                            </TableCell>,
                            tokensPerSec: <TableCell className="text-right">
                              <UsageTokensPerSec log={log} />
                            </TableCell>,
                            cost: <TableCell className="text-right">
                              <UsageCostCell log={log} usdPerPercent={quotaRateForLog(log)} />
                            </TableCell>,
                            error: <TableCell>
                              <UsageErrorSummaryCell log={log} />
                            </TableCell>,
                            time: <TableCell className={`${usageTableMonoClass} text-right whitespace-nowrap`}>
                              <UsageTimeCell value={log.created_at} />
                            </TableCell>,
                            conversation: <TableCell>
                              <div className="flex items-center gap-1.5">
                                <UsageConversation log={log} />
                              </div>
                            </TableCell>,
                          }
                          return (
                            <TableRow className={cn(insertedLogKeys.has(rowKey) && 'usage-log-insert')} data-request-state={log.request_state || 'completed'}>
                              {displayedColumns.map((column) => <Fragment key={column}>{cells[column]}</Fragment>)}
                            </TableRow>
                          )
                        }}</AnimatedUsageLog>
                      )
                    })}
                  </TableBody>
                </Table>
                </TooltipProvider>
              </div>
              <Pagination
                page={currentPage}
                totalPages={totalPages}
                onPageChange={setPage}
                totalItems={logsTotal}
                pageSize={pageSize}
                pageSizeOptions={pageSizeOptions}
                onPageSizeChange={(nextPageSize) => {
                  setPageSize(nextPageSize)
                  setPage(1)
                }}
              />
            </StateShell>
          </CardContent>
        </Card>
        </div>

        {confirmDialog}
      </>
    </StateShell>
  )
}
