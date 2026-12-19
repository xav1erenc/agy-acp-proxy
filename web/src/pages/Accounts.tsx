import { useState } from 'react'
import {
  MoreHorizontal,
  Plus,
  Power,
  PowerOff,
  RefreshCw,
  Trash2,
  Weight,
  KeyRound,
} from 'lucide-react'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { toast } from 'sonner'
import type { AccountStatus } from '@/lib/api'
import { api, runAction, usePolling } from '@/lib/hooks'

function formatCooldown(ms: number): string {
  if (ms <= 0) return '—'
  const total = Math.ceil(ms / 1000)
  if (total < 60) return `${total}s`
  return `${Math.floor(total / 60)}m ${total % 60}s`
}

export function AccountsPage() {
  const { data, error, refresh } = usePolling(() => api.accounts(), 3000)

  const [addOpen, setAddOpen] = useState(false)
  const [newName, setNewName] = useState('')
  const [newWeight, setNewWeight] = useState('1')
  const [adding, setAdding] = useState(false)

  const [weightTarget, setWeightTarget] = useState<AccountStatus | null>(null)
  const [weightValue, setWeightValue] = useState('1')

  const [removeTarget, setRemoveTarget] = useState<AccountStatus | null>(null)
  const [deleteHome, setDeleteHome] = useState(false)
  const [removing, setRemoving] = useState(false)

  const [usageTarget, setUsageTarget] = useState<AccountStatus | null>(null)
  const [usageBody, setUsageBody] = useState<string>('')
  const [usageError, setUsageError] = useState<string | null>(null)
  const [usageLoading, setUsageLoading] = useState(false)

  const accounts = data ?? []

  async function submitAdd() {
    const name = newName.trim()
    if (!name) {
      toast.error('Account name is required')
      return
    }
    const weight = Number.parseInt(newWeight, 10)
    if (!Number.isInteger(weight) || weight <= 0) {
      toast.error('Weight must be a positive integer')
      return
    }
    setAdding(true)
    try {
      await api.addAccount({ name, weight })
      toast.success(`Account "${name}" added`)
      setAddOpen(false)
      setNewName('')
      setNewWeight('1')
      await refresh()
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err))
    } finally {
      setAdding(false)
    }
  }

  async function toggleEnabled(account: AccountStatus, enabled: boolean) {
    const result = await runAction(() =>
      api.patchAccount(account.name, { enabled }),
    )
    if (!result.ok) {
      toast.error(result.message)
      return
    }
    toast.success(`${account.name} ${enabled ? 'enabled' : 'disabled'}`)
    await refresh()
  }

  async function submitWeight() {
    if (!weightTarget) return
    const weight = Number.parseInt(weightValue, 10)
    if (!Number.isInteger(weight) || weight <= 0) {
      toast.error('Weight must be a positive integer')
      return
    }
    const result = await runAction(() => api.patchAccount(weightTarget.name, { weight }))
    if (!result.ok) {
      toast.error(result.message)
      return
    }
    toast.success(`${weightTarget.name} weight set to ${weight}`)
    setWeightTarget(null)
    await refresh()
  }

  async function submitRemove() {
    if (!removeTarget) return
    setRemoving(true)
    try {
      const result = await runAction(() =>
        api.deleteAccount(removeTarget.name, { force: true, delete_home: deleteHome }),
      )
      if (!result.ok) {
        toast.error(result.message)
        return
      }
      toast.success(`Account "${removeTarget.name}" removed`)
      setRemoveTarget(null)
      setDeleteHome(false)
      await refresh()
    } finally {
      setRemoving(false)
    }
  }

  async function openUsage(account: AccountStatus) {
    setUsageTarget(account)
    setUsageBody('')
    setUsageError(null)
    setUsageLoading(true)
    try {
      const usage = await api.usage(account.name)
      setUsageBody(JSON.stringify(usage, null, 2))
    } catch (err) {
      setUsageError(err instanceof Error ? err.message : String(err))
    } finally {
      setUsageLoading(false)
    }
  }

  return (
    <div className="space-y-4">
      <div className="flex items-center justify-between gap-3">
        <div>
          <h2 className="font-heading text-lg font-semibold">Accounts</h2>
          <p className="text-sm text-muted-foreground">
            Each account runs with its own isolated home; credentials are never shared.
          </p>
        </div>
        <div className="flex gap-2">
          <Button variant="outline" size="sm" onClick={() => void refresh()}>
            <RefreshCw className="size-4" />
            Refresh
          </Button>
          <Button size="sm" onClick={() => setAddOpen(true)}>
            <Plus className="size-4" />
            Add account
          </Button>
        </div>
      </div>

      {error && accounts.length === 0 ? (
        <Alert variant="destructive">
          <AlertTitle>Could not load accounts</AlertTitle>
          <AlertDescription>{error}</AlertDescription>
        </Alert>
      ) : null}

      <div className="rounded-xl border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Name</TableHead>
              <TableHead className="text-right">Weight</TableHead>
              <TableHead>Signed in</TableHead>
              <TableHead>Cooldown</TableHead>
              <TableHead className="text-right">Sessions</TableHead>
              <TableHead>Enabled</TableHead>
              <TableHead className="w-12" />
            </TableRow>
          </TableHeader>
          <TableBody>
            {accounts.length === 0 ? (
              <TableRow>
                <TableCell colSpan={7} className="h-24 text-center text-muted-foreground">
                  No accounts configured yet.
                </TableCell>
              </TableRow>
            ) : (
              accounts.map((a) => (
                <TableRow key={a.id}>
                  <TableCell>
                    <div className="flex flex-col">
                      <span className="font-medium">{a.name}</span>
                      <span className="truncate font-mono text-xs text-muted-foreground" title={a.home}>
                        {a.home}
                      </span>
                    </div>
                  </TableCell>
                  <TableCell className="text-right tabular-nums">{a.weight}</TableCell>
                  <TableCell>
                    {a.signed_in ? (
                      <Badge variant="outline" className="text-emerald-600">
                        yes
                      </Badge>
                    ) : (
                      <Badge variant="destructive">no</Badge>
                    )}
                  </TableCell>
                  <TableCell className="tabular-nums text-muted-foreground">
                    {formatCooldown(a.cooldown_ms)}
                  </TableCell>
                  <TableCell className="text-right tabular-nums">{a.active_sessions}</TableCell>
                  <TableCell>
                    <Switch
                      checked={a.enabled}
                      onCheckedChange={(v) => void toggleEnabled(a, v)}
                      aria-label={`Enable ${a.name}`}
                    />
                  </TableCell>
                  <TableCell>
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <Button variant="ghost" size="icon" aria-label={`Actions for ${a.name}`}>
                          <MoreHorizontal className="size-4" />
                        </Button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end">
                        <DropdownMenuLabel>{a.name}</DropdownMenuLabel>
                        <DropdownMenuSeparator />
                        <DropdownMenuItem
                          onSelect={(e) => {
                            e.preventDefault()
                            void openUsage(a)
                          }}
                        >
                          <KeyRound className="size-4" />
                          View usage
                        </DropdownMenuItem>
                        <DropdownMenuItem
                          onSelect={(e) => {
                            e.preventDefault()
                            setWeightValue(String(a.weight))
                            setWeightTarget(a)
                          }}
                        >
                          <Weight className="size-4" />
                          Set weight
                        </DropdownMenuItem>
                        <DropdownMenuItem
                          onSelect={(e) => {
                            e.preventDefault()
                            void toggleEnabled(a, !a.enabled)
                          }}
                        >
                          {a.enabled ? (
                            <>
                              <PowerOff className="size-4" />
                              Disable
                            </>
                          ) : (
                            <>
                              <Power className="size-4" />
                              Enable
                            </>
                          )}
                        </DropdownMenuItem>
                        <DropdownMenuSeparator />
                        <DropdownMenuItem
                          variant="destructive"
                          onSelect={(e) => {
                            e.preventDefault()
                            setRemoveTarget(a)
                            setDeleteHome(false)
                          }}
                        >
                          <Trash2 className="size-4" />
                          Remove
                        </DropdownMenuItem>
                      </DropdownMenuContent>
                    </DropdownMenu>
                  </TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>

      {accounts.some((a) => a.last_error) ? (
        <Alert variant="destructive">
          <AlertTitle>Recent errors</AlertTitle>
          <AlertDescription>
            {accounts
              .filter((a) => a.last_error)
              .map((a) => `${a.name}: ${a.last_error}`)
              .join(' · ')}
          </AlertDescription>
        </Alert>
      ) : null}

      {/* Add account */}
      <Dialog open={addOpen} onOpenChange={setAddOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Add account</DialogTitle>
            <DialogDescription>
              Creates an isolated home under the managed accounts directory. Sign in afterwards
              with <code className="font-mono">agy-acp-proxy account login {newName || 'NAME'}</code>.
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            <div className="space-y-2">
              <Label htmlFor="acc-name">Name</Label>
              <Input
                id="acc-name"
                value={newName}
                onChange={(e) => setNewName(e.target.value)}
                placeholder="work"
                autoFocus
                onKeyDown={(e) => {
                  if (e.key === 'Enter') void submitAdd()
                }}
              />
            </div>
            <div className="space-y-2">
              <Label htmlFor="acc-weight">Weight</Label>
              <Input
                id="acc-weight"
                type="number"
                min={1}
                value={newWeight}
                onChange={(e) => setNewWeight(e.target.value)}
              />
              <p className="text-xs text-muted-foreground">
                Relative share of new sessions in the round-robin.
              </p>
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setAddOpen(false)}>
              Cancel
            </Button>
            <Button onClick={() => void submitAdd()} disabled={adding}>
              {adding ? 'Adding…' : 'Add account'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Set weight */}
      <Dialog
        open={weightTarget !== null}
        onOpenChange={(open) => {
          if (!open) setWeightTarget(null)
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Set weight — {weightTarget?.name}</DialogTitle>
            <DialogDescription>
              Higher weights receive a larger share of newly created sessions.
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-2">
            <Label htmlFor="acc-weight-edit">Weight</Label>
            <Input
              id="acc-weight-edit"
              type="number"
              min={1}
              value={weightValue}
              onChange={(e) => setWeightValue(e.target.value)}
              autoFocus
              onKeyDown={(e) => {
                if (e.key === 'Enter') void submitWeight()
              }}
            />
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setWeightTarget(null)}>
              Cancel
            </Button>
            <Button onClick={() => void submitWeight()}>Save</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Remove account */}
      <Dialog
        open={removeTarget !== null}
        onOpenChange={(open) => {
          if (!open) setRemoveTarget(null)
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Remove {removeTarget?.name}?</DialogTitle>
            <DialogDescription>
              The account is removed from configuration. Its home is kept unless you delete it
              below; existing sessions are force-closed.
            </DialogDescription>
          </DialogHeader>
          <label className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={deleteHome}
              onChange={(e) => setDeleteHome(e.target.checked)}
              className="size-4"
            />
            Also delete the managed home directory
          </label>
          <DialogFooter>
            <Button variant="outline" onClick={() => setRemoveTarget(null)}>
              Cancel
            </Button>
            <Button variant="destructive" onClick={() => void submitRemove()} disabled={removing}>
              {removing ? 'Removing…' : 'Remove'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Usage */}
      <Dialog
        open={usageTarget !== null}
        onOpenChange={(open) => {
          if (!open) setUsageTarget(null)
        }}
      >
        <DialogContent className="max-w-2xl">
          <DialogHeader>
            <DialogTitle>Usage — {usageTarget?.name}</DialogTitle>
            <DialogDescription>From the official CLI&apos;s usage --json.</DialogDescription>
          </DialogHeader>
          {usageLoading ? (
            <p className="text-sm text-muted-foreground">Loading…</p>
          ) : usageError ? (
            <Alert variant="destructive">
              <AlertTitle>Usage query failed</AlertTitle>
              <AlertDescription>{usageError}</AlertDescription>
            </Alert>
          ) : (
            <pre className="max-h-80 overflow-auto rounded-lg bg-muted p-3 text-xs">
              {usageBody}
            </pre>
          )}
        </DialogContent>
      </Dialog>
    </div>
  )
}
