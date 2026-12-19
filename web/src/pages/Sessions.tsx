import { RefreshCw } from 'lucide-react'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { api, usePolling } from '@/lib/hooks'

function formatWhen(iso: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return '—'
  return d.toLocaleString()
}

export function SessionsPage() {
  const { data, error, refresh } = usePolling(() => api.sessions(), 3000)
  const sessions = data ?? []

  return (
    <div className="space-y-4">
      <div className="flex items-center justify-between gap-3">
        <div>
          <h2 className="font-heading text-lg font-semibold">Sessions</h2>
          <p className="text-sm text-muted-foreground">
            Public session IDs stay stable even when a session migrates between accounts.
          </p>
        </div>
        <Button variant="outline" size="sm" onClick={() => void refresh()}>
          <RefreshCw className="size-4" />
          Refresh
        </Button>
      </div>

      {error && sessions.length === 0 ? (
        <Alert variant="destructive">
          <AlertTitle>Could not load sessions</AlertTitle>
          <AlertDescription>{error}</AlertDescription>
        </Alert>
      ) : null}

      <div className="rounded-xl border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Session</TableHead>
              <TableHead>Account</TableHead>
              <TableHead className="text-right">Generation</TableHead>
              <TableHead>Status</TableHead>
              <TableHead>Updated</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {sessions.length === 0 ? (
              <TableRow>
                <TableCell colSpan={5} className="h-24 text-center text-muted-foreground">
                  No sessions yet.
                </TableCell>
              </TableRow>
            ) : (
              sessions.map((s) => (
                <TableRow key={s.id}>
                  <TableCell>
                    <div className="flex flex-col">
                      <span className="font-mono text-xs">{s.id}</span>
                      {s.title ? (
                        <span className="truncate text-xs text-muted-foreground">{s.title}</span>
                      ) : null}
                    </div>
                  </TableCell>
                  <TableCell>
                    {s.account || (
                      <span className="text-muted-foreground">{s.account_id || '—'}</span>
                    )}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">{s.generation}</TableCell>
                  <TableCell>
                    {s.live ? (
                      <Badge variant="outline" className="text-emerald-600">
                        live
                      </Badge>
                    ) : (
                      <Badge variant="secondary">idle</Badge>
                    )}
                  </TableCell>
                  <TableCell className="text-muted-foreground">
                    {formatWhen(s.updated_at)}
                  </TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>
    </div>
  )
}
