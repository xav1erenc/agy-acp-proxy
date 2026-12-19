import { useEffect, useState } from 'react'
import { Activity, RefreshCw, Server, Users } from 'lucide-react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Separator } from '@/components/ui/separator'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Toaster } from '@/components/ui/sonner'
import { AccountsPage } from '@/pages/Accounts'
import { OverviewPage } from '@/pages/Overview'
import { SessionsPage } from '@/pages/Sessions'
import { api, usePolling } from '@/lib/hooks'
import { toast } from 'sonner'

type Tab = 'overview' | 'accounts' | 'sessions'

const TABS: Tab[] = ['overview', 'accounts', 'sessions']

function tabFromHash(): Tab {
  const raw = window.location.hash.replace(/^#\/?/, '')
  return (TABS as string[]).includes(raw) ? (raw as Tab) : 'overview'
}

export default function App() {
  const [tab, setTab] = useState<Tab>(tabFromHash)
  const { data: status, error, updatedAt, refresh } = usePolling(() => api.status(), 3000)

  // Keep the address bar in sync so tabs are deep-linkable.
  useEffect(() => {
    const onHash = () => setTab(tabFromHash())
    window.addEventListener('hashchange', onHash)
    return () => window.removeEventListener('hashchange', onHash)
  }, [])

  function selectTab(next: Tab) {
    setTab(next)
    if (window.location.hash !== `#${next}`) {
      window.location.hash = next
    }
  }

  async function reloadConfig() {
    try {
      await api.reload()
      await refresh()
      toast.success('Configuration reloaded')
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err))
    }
  }

  return (
    <div className="flex min-h-svh flex-col bg-background text-foreground">
      <header className="sticky top-0 z-10 border-b bg-background/95 backdrop-blur supports-[backdrop-filter]:bg-background/60">
        <div className="mx-auto flex h-14 max-w-6xl items-center gap-3 px-4">
          <div className="flex items-center gap-2 font-heading text-sm font-semibold">
            <Server className="size-4" />
            agy-acp-proxy
          </div>
          <Separator orientation="vertical" className="h-5" />
          <div className="flex items-center gap-2">
            {error ? (
              <Badge variant="destructive">daemon unreachable</Badge>
            ) : status?.ok ? (
              <Badge variant="outline" className="gap-1.5">
                <span className="size-1.5 rounded-full bg-emerald-500" />
                running
              </Badge>
            ) : (
              <Badge variant="secondary">connecting…</Badge>
            )}
            <span className="hidden text-xs text-muted-foreground sm:inline">
              v{status?.version ?? '—'}
              {updatedAt ? ` · updated ${updatedAt.toLocaleTimeString()}` : ''}
            </span>
          </div>
          <div className="ml-auto flex items-center gap-2">
            <Button
              variant="ghost"
              size="sm"
              onClick={() => void refresh()}
              aria-label="Refresh"
            >
              <RefreshCw className="size-4" />
            </Button>
            <Button variant="outline" size="sm" onClick={() => void reloadConfig()}>
              Reload config
            </Button>
          </div>
        </div>
      </header>

      <main className="mx-auto w-full max-w-6xl flex-1 px-4 py-6">
        <Tabs value={tab} onValueChange={(v) => selectTab(v as Tab)}>
          <TabsList className="mb-6">
            <TabsTrigger value="overview" className="gap-1.5">
              <Activity className="size-3.5" />
              Overview
            </TabsTrigger>
            <TabsTrigger value="accounts" className="gap-1.5">
              <Users className="size-3.5" />
              Accounts
            </TabsTrigger>
            <TabsTrigger value="sessions" className="gap-1.5">
              <Server className="size-3.5" />
              Sessions
            </TabsTrigger>
          </TabsList>

          <TabsContent value="overview">
            <OverviewPage status={status} error={error} />
          </TabsContent>
          <TabsContent value="accounts">
            <AccountsPage />
          </TabsContent>
          <TabsContent value="sessions">
            <SessionsPage />
          </TabsContent>
        </Tabs>
      </main>

      <footer className="border-t py-3">
        <div className="mx-auto max-w-6xl px-4 text-xs text-muted-foreground">
          {status?.socket ? `socket: ${status.socket}` : 'local dashboard · loopback only'}
        </div>
      </footer>
      <Toaster richColors position="top-right" />
    </div>
  )
}
