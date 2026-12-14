import { useSyncExternalStore } from 'react'
import { useTranslation } from 'react-i18next'
import { formatBeijingTime } from '../utils/time'

// Share one local clock across the visible account list. No quota refresh is needed.
const listeners = new Set<() => void>()
let clock: number | undefined
let now = Date.now()
function tick() {
  now = Date.now()
  listeners.forEach(notify => notify())
}
function subscribe(notify: () => void) {
  if (!listeners.size) {
    now = Date.now()
    clock = window.setInterval(tick, 15_000)
    document.addEventListener('visibilitychange', tick)
  }
  listeners.add(notify)
  return () => {
    listeners.delete(notify)
    if (!listeners.size) {
      window.clearInterval(clock)
      document.removeEventListener('visibilitychange', tick)
    }
  }
}
const readClock = () => now
const noClock = () => () => {}

export default function AccountUsageBar({ label, pct, resetAt, detailText, windowSeconds, showReset = true }: {
  label: string
  pct: number | null
  resetAt?: string
  detailText?: string
  windowSeconds?: number
  showReset?: boolean
}) {
  const { t } = useTranslation()
  const current = useSyncExternalStore(resetAt ? subscribe : noClock, readClock)
  const remaining = resetAt ? Date.parse(resetAt) - current : NaN
  const resetTime = showReset && resetAt && remaining > 0 ? formatBeijingTime(resetAt, '') : ''
  const used = pct !== null && Number.isFinite(pct) ? Math.max(0, Math.min(100, pct)) : null
  const duration = (windowSeconds ?? 0) * 1000
  const budget = used !== null && remaining > 0 && remaining <= duration && Number.isFinite(duration)
    ? (1 - remaining / duration) * 100 : null
  const excess = used !== null && budget !== null ? Math.max(0, used - budget) : 0
  const actual = used !== null ? `${used.toFixed(1)}%` : t('keyUsageAccounts.unknown')
  const color = budget !== null ? 'bg-emerald-500' : used !== null && used >= 90 ? 'bg-red-500'
    : used !== null && used >= 70 ? 'bg-amber-500' : 'bg-emerald-500'
  const hint = budget === null ? undefined : [
    t('accounts.usageBudgetHint', { budget: budget.toFixed(1), actual }),
    excess >= 0.05 && t('accounts.usageBudgetOver', { amount: excess.toFixed(1) }),
  ].filter(Boolean).join(' · ')

  const budgetLabel = budget === null ? '' : `${Number(budget.toFixed(1))}%`
  return <div className="account-usage-window" title={hint}>
    <div className={`flex items-center gap-1.5 ${budget !== null ? 'pt-3' : ''}`}>
      <span className="w-10 shrink-0 text-[11px] font-medium text-muted-foreground">{label}</span>
      <div className="account-usage-track relative h-1.5 w-[88px] shrink-0 rounded-full bg-muted"
        role={used !== null ? 'progressbar' : undefined} aria-label={label}
        aria-valuemin={used !== null ? 0 : undefined} aria-valuemax={used !== null ? 100 : undefined}
        aria-valuenow={used ?? undefined} aria-valuetext={hint ?? actual}>
        <div className="absolute inset-0 overflow-hidden rounded-full">
          {budget !== null && <div className="absolute inset-y-0 left-0 bg-gray-600 dark:bg-gray-400" style={{ width: `${budget}%` }} />}
          {used !== null && <div className={`relative flex h-full overflow-hidden transition-[width] ${color} ${budget === null ? 'rounded-full' : ''}`} style={{ width: `${used}%` }}>
            {excess > 0 && <div className="ml-auto h-full bg-orange-500" style={{ width: `${excess / used * 100}%` }} />}
          </div>}
        </div>
        {budget !== null && <>
          <span className="account-usage-budget-label absolute bottom-full mb-1 -translate-x-1/2 whitespace-nowrap text-[10px] font-medium leading-3 tabular-nums text-gray-600 dark:text-gray-300"
            style={{ left: `clamp(min(50%, 2rem), ${budget}%, max(50%, 100% - 2rem))` }}>
            <span>{t('accounts.usageBudget')} </span>{budgetLabel}
          </span>
          <span className="absolute -inset-y-0.5 w-px -translate-x-1/2 rounded-full bg-gray-800 dark:bg-gray-200"
            style={{ left: `${budget}%` }} />
        </>}
      </div>
      <span className="w-[42px] shrink-0 text-right text-[12px] font-semibold tabular-nums">{actual}</span>
    </div>
    <div className="account-usage-window__details">
      {detailText && <div className="account-usage-meta mt-0.5 pl-[46px] text-[11px] font-medium text-muted-foreground">{detailText}</div>}
      {resetTime && <div className="account-usage-meta mt-0.5 pl-[46px] text-[11px] font-medium text-muted-foreground" title={resetTime}>⏱ {resetTime.slice(5)}</div>}
    </div>
  </div>
}
