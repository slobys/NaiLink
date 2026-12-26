import type { RouterMenuHost } from '~/utils/router-menu'
import { useStore } from '@nanostores/react'
import { useQueryClient } from '@tanstack/react-query'
import { useEffect, useRef, useState } from 'react'

import { Outlet, useLocation, useNavigate } from 'react-router-dom'
import { HeaderWithActions } from '~/components/Header'
import { RouterHeader } from '~/components/RouterHeader'
import { QUERY_KEY_GENERAL } from '~/constants'
import { useRouterMaintenanceQuery } from '~/hooks/useRouterMaintenance'
import { useInitialize } from '~/initialize'
import { isMockMode } from '~/mocks'
import { endpointURLAtom, tokenAtom } from '~/store'
import { refreshStaleRouterMenu } from '~/utils/router-menu'
import { routerMode } from '~/utils/router-mode'
import { bindRouterNavigation } from '~/utils/router-navigation'

export function MainLayout() {
  const navigate = useNavigate()
  const { pathname } = useLocation()
  const token = useStore(tokenAtom)
  const endpointURL = useStore(endpointURLAtom)
  const initialize = useInitialize()
  const queries = useQueryClient()
  const [ready, setReady] = useState(!routerMode)
  const [error, setError] = useState('')
  const maintenance = useRouterMaintenanceQuery(routerMode && !isMockMode())
  const checking = routerMode && !isMockMode() && maintenance.isPending
  const restoring = !!maintenance.data?.restoring
  const wasRestoring = useRef(false)

  useEffect(() => {
    if (checking) return
    if (wasRestoring.current && !restoring) {
      // The saved running flag can change if the actual reload fails.
      void queries.invalidateQueries({ predicate: (q) => q.queryKey[0] !== 'router-maintenance' })
    }
    wasRestoring.current = restoring
    if (routerMode && ready) return
    let active = true
    async function prepare() {
      if (
        routerMode &&
        window.parent !== window &&
        (await refreshStaleRouterMenu(window.parent as unknown as RouterMenuHost))
      )
        return
      if (!active) return
      const initialized = await initialize(restoring)
      if (active && initialized !== false) setReady(true)
    }
    prepare().catch(() => {
      if (active && !restoring) setError('面板初始化失败，请刷新页面或查看运行日志。')
    })
    return () => {
      active = false
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [checking, restoring])

  useEffect(() => {
    // Skip authentication check in mock mode
    if (isMockMode() || routerMode) return

    if (!endpointURL || !token) {
      navigate('/setup')
    }
  }, [endpointURL, navigate, token])

  useEffect(() => {
    if (!routerMode || !ready || window.parent === window) return
    try {
      return bindRouterNavigation(window.parent, (route) => {
        // The outer LuCI URL owns history; do not add a second iframe entry.
        navigate(route, { replace: true })
        void queries.invalidateQueries({ queryKey: QUERY_KEY_GENERAL })
        window.scrollTo(0, 0)
      })
    } catch {
      // Alternate/cross-origin hosts retain ordinary LuCI navigation.
    }
  }, [navigate, queries, ready])

  if (routerMode && !ready) return <div className="p-6">{error || '正在准备面板…'}</div>

  return (
    <div className={`flex min-h-dvh flex-col ${routerMode ? 'router-panel bg-background' : 'bg-pattern'}`}>
      {routerMode ? <RouterHeader /> : <HeaderWithActions />}
      <main className="flex-1" inert={restoring && pathname !== '/logs'}>
        <div
          className={`container mx-auto max-w-[1400px] px-4 lg:px-8 ${routerMode ? 'py-4 lg:py-5' : 'py-6 lg:py-7'}`}
        >
          <Outlet />
        </div>
      </main>
      {!routerMode && (
        <footer className="h-14 border-t bg-card/50 backdrop-blur-sm flex items-center justify-center">
          <p className="text-xs text-muted-foreground font-light tracking-wide">
            Made with <span className="inline-block animate-pulse text-primary">●</span> by{' '}
            <a
              href="https://github.com/daeuniverse"
              target="_blank"
              rel="noopener noreferrer"
              className="text-primary hover:underline underline-offset-4 transition-colors hover:text-primary/80"
            >
              @daeuniverse
            </a>
          </p>
        </footer>
      )}
    </div>
  )
}
