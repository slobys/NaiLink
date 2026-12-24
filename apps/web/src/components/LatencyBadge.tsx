import type { NodeLatencyProbeResult } from '~/apis'
import { useTranslation } from 'react-i18next'
import { cn } from '~/lib/utils'
import { formatLatencyDescription, formatLatencyLabel, hasMeasuredLatency, hasReusedLatency, latencyTone } from '~/utils/latency'

const tones = {
  good: 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-300',
  warning: 'bg-amber-500/15 text-amber-800 dark:text-amber-300',
  bad: 'bg-red-500/15 text-red-700 dark:text-red-300',
  unmeasured: 'bg-muted text-muted-foreground',
}

export function LatencyBadge({ result, fallback }: { result?: NodeLatencyProbeResult; fallback?: string }) {
  const { t } = useTranslation()
  const tone = latencyTone(result)
  const hasPair = result?.source === 'manual' && hasMeasuredLatency(result)
  const label = formatLatencyLabel(result, t)
  const reuseMs = hasReusedLatency(result) ? result?.steadyMs : undefined
  const description = formatLatencyDescription(result, t)
  const accessibleLabel = description && !hasPair ? [label, description].filter(Boolean).join('. ') : description
  return (
    <span
      data-latency-tone={tone}
      data-latency-source={result?.source}
      data-latency-cold-ms={result?.source === 'manual' ? result.latencyMs : undefined}
      data-latency-steady-ms={reuseMs}
      title={description}
      aria-label={accessibleLabel}
      className={cn(
        'inline-flex max-w-full items-center gap-1 whitespace-nowrap rounded-full px-2 py-1 text-xs font-semibold tabular-nums',
        tones[tone],
        hasPair && 'rounded-lg',
      )}
    >
      <span aria-hidden="true" className="size-1.5 shrink-0 rounded-full bg-current" />
      {result?.source === 'automatic' && <span data-latency-source-label>{t('latency.automaticShort')}</span>}
      {hasPair ? (
        <span className="grid min-w-0 text-left leading-none">
          <span>
            {t('latency.manualShort')} {label}
          </span>
          <span className="font-normal">
            {t('latency.reuseShort')} {reuseMs == null ? '—' : `${reuseMs} ms`}
          </span>
        </span>
      ) : (
        <span className="min-w-0 truncate">{label || fallback || t('panel.notTested')}</span>
      )}
    </span>
  )
}
