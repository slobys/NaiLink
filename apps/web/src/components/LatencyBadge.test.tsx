import type { NodeLatencyProbeResult } from '~/apis'
import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it, vi } from 'vitest'
import { LatencyBadge } from './LatencyBadge'

vi.mock('react-i18next', () => ({
  useTranslation: () => ({ t: (key: string) => key }),
}))

const result: NodeLatencyProbeResult = {
  id: 'fixture',
  alive: true,
  latencyMs: 592,
  testedAt: '',
  source: 'manual',
}

describe('LatencyBadge', () => {
  it('shows both first and verified reused latency in the badge', () => {
    const html = renderToStaticMarkup(<LatencyBadge result={{ ...result, steadyMs: 65 }} />)
    expect(html).toContain('latency.manualShort 592 ms')
    expect(html).toContain('latency.reuseShort 65 ms')
    expect(html).toContain('data-latency-steady-ms="65"')
  })

  it('shows a dash when reuse could not be measured', () => {
    const html = renderToStaticMarkup(<LatencyBadge result={result} />)
    expect(html).toContain('latency.manualShort 592 ms')
    expect(html).toContain('latency.reuseShort —')
    expect(html).not.toContain('data-latency-steady-ms')
  })

  it('keeps automatic and failed results as single measurements', () => {
    for (const row of [{ ...result, source: 'automatic' as const, steadyMs: 65 }, { ...result, alive: false }]) {
      expect(renderToStaticMarkup(<LatencyBadge result={row} />)).not.toContain('latency.reuseShort')
    }
  })
})
