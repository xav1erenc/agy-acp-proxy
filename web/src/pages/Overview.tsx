import { AlertTriangle, Clock, Cpu, Gauge, Layers, Plug } from 'lucide-react'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import type { Status } from '@/lib/api'

function formatUptime(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 0) return '—'
  const s = Math.floor(seconds)
  const d = Math.floor(s / 86400)
  const h = Math.floor((s % 86400) / 3600)
  const m = Math.floor((s % 3600) / 60)
  const sec = s % 60
  if (d > 0) return `${d}d ${h}h ${m}m`
  if (h > 0) return `${h}h ${m}m ${sec}s`
  if (m > 0) return `${m}m ${sec}s`
  return `${sec}s`
}

function StatCard({
  title,
  value,
  hint,
  icon,
}: {
  title: string
  value: string
  hint?: string
  icon: React.ReactNode
}) {
  return (
    <Card>
      <CardHeader className="flex-row items-center justify-between gap-2 space-y-0">
        <CardTitle className="text-sm font-medium text-muted-foreground">{title}</CardTitle>
        <span className="text-muted-foreground">{icon}</span>
      </CardHeader>
      <CardContent>
        <div className="font-heading text-2xl font-semibold tracking-tight">{value}</div>
        {hint ? (
          <p className="mt-1 truncate text-xs text-muted-foreground">{hint}</p>
        ) : null}
      </CardContent>
    </Card>
  )
}

export function OverviewPage({ status, error }: { status: Status | null; error: string | null }) {
  if (error && !status) {
    return (
      <Alert variant="destructive">
        <AlertTriangle className="size-4" />
        <AlertTitle>Daemon unreachable</AlertTitle>
        <AlertDescription>
          {error}. Start it with <code className="font-mono">agy-acp-proxy daemon start</code>.
        </AlertDescription>
      </Alert>
    )
  }

  const accounts = status?.accounts ?? []
  const enabled = accounts.filter((a) => a.enabled)
  const signedIn = accounts.filter((a) => a.signed_in)
  const cooling = accounts.filter((a) => a.cooldown_ms > 0)

  return (
    <div className="space-y-6">
      <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
        <StatCard
          title="Uptime"
          value={formatUptime(status?.uptime_seconds ?? 0)}
          hint={status?.pid ? `pid ${status.pid}` : undefined}
          icon={<Clock className="size-4" />}
        />
        <StatCard
          title="Connections"
          value={String(status?.connections ?? 0)}
          hint="active ACP clients"
          icon={<Plug className="size-4" />}
        />
        <StatCard
          title="Live sessions"
          value={String(status?.sessions ?? 0)}
          hint="pinned to an account"
          icon={<Layers className="size-4" />}
        />
        <StatCard
          title="Accounts"
          value={`${enabled.length}/${accounts.length}`}
          hint={`${signedIn.length} signed in`}
          icon={<Cpu className="size-4" />}
        />
      </div>

      {cooling.length > 0 ? (
        <Alert>
          <Gauge className="size-4" />
          <AlertTitle>{cooling.length} account(s) cooling down</AlertTitle>
          <AlertDescription>
            {cooling.map((a) => `${a.name} (${Math.ceil(a.cooldown_ms / 1000)}s)`).join(', ')}
          </AlertDescription>
        </Alert>
      ) : null}

      <Card>
        <CardHeader>
          <CardTitle>Accounts at a glance</CardTitle>
          <CardDescription>
            Weighted round-robin picks a new session&apos;s account; existing sessions stay pinned.
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-3">
          {accounts.length === 0 ? (
            <p className="text-sm text-muted-foreground">
              No accounts yet — add one on the Accounts tab.
            </p>
          ) : (
            accounts.map((a) => (
              <div
                key={a.id}
                className="flex flex-wrap items-center gap-2 rounded-lg border px-3 py-2 text-sm"
              >
                <span className="font-medium">{a.name}</span>
                <Badge variant="outline">weight {a.weight}</Badge>
                {a.enabled ? (
                  <Badge variant="secondary">enabled</Badge>
                ) : (
                  <Badge variant="outline">disabled</Badge>
                )}
                {a.signed_in ? (
                  <Badge variant="outline" className="text-emerald-600">
                    signed in
                  </Badge>
                ) : (
                  <Badge variant="destructive">not signed in</Badge>
                )}
                {a.active_sessions > 0 ? (
                  <Badge variant="secondary">{a.active_sessions} session(s)</Badge>
                ) : null}
                {a.cooldown_ms > 0 ? (
                  <Badge variant="outline">cooldown {Math.ceil(a.cooldown_ms / 1000)}s</Badge>
                ) : null}
                {a.last_error ? (
                  <span className="w-full truncate text-xs text-destructive" title={a.last_error}>
                    {a.last_error}
                  </span>
                ) : null}
              </div>
            ))
          )}
        </CardContent>
      </Card>
    </div>
  )
}
