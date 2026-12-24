import type { ConnectivitySample, ConnectivityStatus } from '~/utils/connectivity'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { RefreshCw } from 'lucide-react'
import { useEffect, useState } from 'react'
import { useGeneralQuery } from '~/apis'
import { ServiceLogo } from '~/components/ServiceLogo'
import { Button } from '~/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '~/components/ui/dialog'
import { Switch } from '~/components/ui/switch'
import { useGQLQueryClient } from '~/contexts'
import { useRouterMaintenance } from '~/hooks/useRouterMaintenance'
import { cn } from '~/lib/utils'
import {
  connectivityAutoKey,
  connectivityLabel,
  connectivityTargets,
  connectivityTone,
  parseConnectivity,
} from '~/utils/connectivity'

const queryKey = ['connectivity-status']
const tones = {
  muted: { text: 'text-muted-foreground', bar: 'bg-muted-foreground/15' },
  ok: { text: 'text-emerald-700 dark:text-emerald-400', bar: 'bg-emerald-500/55' },
  warning: { text: 'text-amber-700 dark:text-amber-400', bar: 'bg-amber-500/60' },
  error: { text: 'text-red-600 dark:text-red-400', bar: 'bg-red-500/60' },
}
function Bar({ sample }: { sample?: ConnectivitySample }) {
  return (
    <span
      className={cn('min-w-0 flex-1 rounded-[1px]', tones[connectivityTone(sample)].bar)}
      style={{
        height: sample
          ? `${sample.status === 'error' ? 4 : Math.min(12, 3 + Math.log2(1 + (sample.latencyMs || 0) / 30) * 2)}px`
          : '3px',
      }}
      title={
        sample
          ? `${new Date(sample.at).toLocaleTimeString()} · ${connectivityLabel(sample)}${sample.latencyMs !== undefined ? ` · ${sample.latencyMs} ms` : ''}`
          : undefined
      }
    />
  )
}

interface WebsiteDiagnosis {
  status: string
  code?: string
  core?: string
  group?: string
  node?: string
  httpStatus?: number
  ms?: Partial<Record<'dns' | 'nativeDns' | 'connect' | 'tls' | 'responseWait' | 'ttfb' | 'reuse', number>>
}

const diagnosisTargets = {
  chatgpt: 'ChatGPT',
  gemini: 'Gemini',
  google: 'Google',
  youtube: 'YouTube',
  github: 'GitHub',
} as const

type DiagnosisTarget = keyof typeof diagnosisTargets

const diagnosisErrors: Record<string, string> = {
  busy: '已有网页诊断在进行，请稍后重试。',
  core_not_ready: '当前代理配置尚未就绪。',
  configuration_changed: '测试期间已应用的配置发生变化，请重试。',
  dns_failed: 'DNS 解析失败。',
  tls_failed: 'TLS 校验失败。',
  timeout: '请求超时。',
  connection_failed: '无法建立连接。',
}

function WebsiteDiagnosisDialog({ enabled }: { enabled: boolean }) {
  const gql = useGQLQueryClient()
  const [open, setOpen] = useState(false)
  const diagnose = useMutation({
    retry: false,
    mutationFn: async (target: DiagnosisTarget) => {
      const data = await gql.request<{ diagnoseWebsite: string }, { target: string }>(
        'mutation DiagnoseWebsite($target: String!) { diagnoseWebsite(target: $target) }',
        { target },
      )
      return JSON.parse(data.diagnoseWebsite) as WebsiteDiagnosis
    },
  })
  const result = diagnose.data
  const paired = diagnose.variables === 'google' || diagnose.variables === 'youtube'
  const native = result?.core === 'sing-box' || result?.core === 'mihomo'
  const stages = [
    [native ? 'nativeDns' : 'dns', native ? 'DNS（独立查询）' : 'DNS 解析'],
    ['connect', native ? '建立连接（含内核解析）' : '建立连接'],
    ['tls', '目标 TLS 握手'],
    ['responseWait', '请求发出后等首字节'],
    ['ttfb', '首连至首字节（总计）'],
  ] as const
  const rows = result
    ? [
        ['内核', result.core],
        ['命中群组', result.group],
        ['实际节点', result.node],
        ...stages.map(([key, name]) => {
          const ms = result.ms?.[key]
          return [name, typeof ms === 'number' ? `${ms} ms` : undefined]
        }),
        ...(paired && result.httpStatus === 204
          ? [['复用连接（第二次请求）', typeof result.ms?.reuse === 'number' ? `${result.ms.reuse} ms` : '未能确认复用']]
          : []),
      ]
    : []
  return (
    <>
      <Button size="sm" variant="outline" onClick={() => setOpen(true)}>
        网页诊断
      </Button>
      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent className="max-h-[85dvh] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>网页诊断</DialogTitle>
            <DialogDescription>
              从路由器按当前生效的分流发起请求。终端专属规则和登录后的对话表现可能不同。
              Google 和 YouTube 会间隔 100 毫秒请求两次，分别测量首连和复用。
            </DialogDescription>
          </DialogHeader>
          <div className="flex flex-wrap gap-2">
            {(Object.keys(diagnosisTargets) as DiagnosisTarget[]).map((target) => (
              <Button
                key={target}
                variant="outline"
                disabled={!enabled || diagnose.isPending}
                onClick={() => diagnose.mutate(target)}
              >
                测试 {diagnosisTargets[target]}
              </Button>
            ))}
          </div>
          {!enabled && (
            <p role="status" className="text-sm text-muted-foreground">
              代理配置生效后可开始测试。
            </p>
          )}
          {diagnose.isPending && (
            <p role="status" className="text-sm text-muted-foreground">
              正在测试…
            </p>
          )}
          {diagnose.isError && (
            <p role="alert" className="text-sm text-destructive">
              无法取得诊断结果，请重试。
            </p>
          )}
          {result && (
            <>
              <p role="status" className="text-sm">
                {diagnose.variables && diagnosisTargets[diagnose.variables]}
                {' · '}
                {result.httpStatus ? `HTTP ${result.httpStatus}` : (diagnosisErrors[result.code ?? ''] ?? '诊断未完成')}
              </p>
              {result.core && (
                <dl className="grid grid-cols-2 gap-2 text-sm">
                  {rows.map(([label, value]) => (
                    <div key={label} className="contents">
                      <dt className="text-muted-foreground">{label}</dt>
                      <dd className="break-all">{value || '未观测到'}</dd>
                    </div>
                  ))}
                </dl>
              )}
            </>
          )}
        </DialogContent>
      </Dialog>
    </>
  )
}

export function ConnectivityOverview() {
  const client = useQueryClient()
  const gql = useGQLQueryClient()
  const { data: general } = useGeneralQuery()
  const { busy } = useRouterMaintenance()
  const [visible, setVisible] = useState(!document.hidden)
  const [automatic, setAutomatic] = useState(() => {
    try {
      return localStorage.getItem(connectivityAutoKey) !== '0'
    } catch {
      return true
    }
  })
  useEffect(() => {
    const update = () => setVisible(!document.hidden)
    document.addEventListener('visibilitychange', update)
    return () => document.removeEventListener('visibilitychange', update)
  }, [])
  const running = general?.general.dae.running === true
  const read = async (refresh: boolean, force: boolean, signal?: AbortSignal) => {
    const data = await gql.request<{ connectivityStatus: string }, { refresh: boolean; force: boolean }>(
      `query ConnectivityStatus($refresh: Boolean!, $force: Boolean!) { connectivityStatus(refresh: $refresh, force: $force) }`,
      { refresh, force },
      signal,
    )
    return parseConnectivity(data.connectivityStatus)
  }
  const query = useQuery({
    queryKey: [...queryKey, automatic],
    queryFn: ({ signal }) => read(automatic && running && !busy, false, signal),
    enabled: visible,
    retry: false,
    refetchOnWindowFocus: false,
    refetchInterval:
      automatic && running && !busy && visible
        ? (q) => (!q.state.error && (q.state.data?.checking || !q.state.data?.checkedAt) ? 2000 : 30000)
        : false,
    refetchIntervalInBackground: false,
    placeholderData: (previous) => previous,
  })
  const manual = useMutation({
    mutationKey: ['connectivity-check'],
    mutationFn: () => read(true, true),
    retry: false,
    onSuccess: (status: ConnectivityStatus) => client.setQueryData([...queryKey, automatic], status),
  })
  // Include current running state: an early read during initial general-query
  // loading must not postpone the first real check by a complete interval.
  useEffect(() => {
    if (running && automatic && visible && !busy) query.refetch()
  }, [running, automatic, visible, busy])
  const checking = query.isFetching || manual.isPending || query.data?.checking
  const error = query.isError || (manual.isError && manual.submittedAt > query.dataUpdatedAt)
  const stateLabel = !general
    ? '正在读取状态'
    : !running
      ? '代理已停止'
      : busy
        ? '配置处理中'
        : query.data?.state === 'changing'
          ? '内核切换中'
          : '路由器视角'
  const enabled = running && !busy && query.data?.state !== 'changing'
  return (
    <section className="col-span-full min-w-0" aria-label="连接检测" data-connectivity>
      <div className="mb-2 flex flex-wrap items-center justify-between gap-2 px-0.5">
        <div className="flex items-center gap-2 text-sm">
          <h2 className="font-semibold">连接检测</h2>
          <span
            className="text-[11px] text-muted-foreground"
            title="从路由器按当前已应用的分流规则检测 HTTP 连通耗时。不是带宽测试，不代表账号可用或地区解锁；按设备设置的分流可能与此不同。"
          >
            {stateLabel}
          </span>
          {!!query.data?.checkedAt && (
            <time
              className="hidden text-[11px] tabular-nums text-muted-foreground sm:inline"
              dateTime={new Date(query.data.checkedAt).toISOString()}
            >
              {new Date(query.data.checkedAt).toLocaleTimeString()}
            </time>
          )}
        </div>
        <div className="flex items-center gap-3">
          <WebsiteDiagnosisDialog enabled={enabled} />
          <label
            className="flex cursor-pointer items-center gap-1.5 text-xs text-muted-foreground"
            htmlFor="connectivity-auto"
          >
            自动检测
            <Switch
              id="connectivity-auto"
              size="xs"
              checked={automatic}
              onCheckedChange={(value) => {
                setAutomatic(value)
                try {
                  localStorage.setItem(connectivityAutoKey, value ? '1' : '0')
                } catch {
                  /* Storage may be disabled. */
                }
              }}
            />
          </label>
          <Button
            variant="ghost"
            size="sm"
            className="h-7 gap-1.5 px-2 text-xs"
            disabled={!enabled || !!checking}
            onClick={() => manual.mutate()}
            aria-busy={!!checking}
          >
            <RefreshCw className={cn('h-3.5 w-3.5', checking && 'motion-safe:animate-spin')} />
            {checking ? '检测中' : '立即检测'}
          </Button>
        </div>
      </div>
      <div className="connection-grid">
        {connectivityTargets.map((target) => {
          const samples = query.data?.targets.find((item) => item.id === target.id)?.samples || []
          const latest = samples.at(-1)
          const tone = tones[enabled ? connectivityTone(latest) : 'muted']
          const available = enabled && latest
          return (
            <article
              key={target.id}
              data-connectivity-target={target.id}
              className="connection-card"
              aria-label={`${target.name}：${available ? connectivityLabel(latest) : stateLabel}${available && latest.latencyMs !== undefined ? `，${latest.latencyMs} 毫秒` : ''}`}
              title={available ? connectivityLabel(latest) : '每 30 秒自动检测；仅在面板可见时运行。'}
            >
              <ServiceLogo service={target.id} />
              <div className="min-w-0 flex-1">
                <h3 className="connection-name">{target.name}</h3>
                <span className="connection-history" aria-hidden="true">
                  {Array.from({ length: 18 }, (_, i) => (
                    <Bar key={i} sample={enabled ? samples[i - (18 - samples.length)] : undefined} />
                  ))}
                </span>
                <span className={cn('connection-result', tone.text)}>
                  {available ? (
                    latest.status === 'ok' ? (
                      <>
                        {latest.latencyMs}
                        <span className="ml-0.5 text-[10px] font-normal">ms</span>
                      </>
                    ) : latest.status === 'restricted' ? (
                      <span className="text-xs">HTTP {latest.httpStatus}</span>
                    ) : (
                      <span className="text-xs">{connectivityLabel(latest).replace('连接', '')}</span>
                    )
                  ) : (
                    <span className="text-xs font-normal">{checking ? '检测中' : '未检测'}</span>
                  )}
                </span>
              </div>
            </article>
          )
        })}
      </div>
      {error && (
        <p role="status" className="mt-2 text-xs text-amber-700 dark:text-amber-400">
          暂时无法读取检测结果，已保留上次数据。可稍后点击“立即检测”重试。
        </p>
      )}
    </section>
  )
}
