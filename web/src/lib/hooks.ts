import { useCallback, useEffect, useRef, useState } from 'react'
import { api, ApiError } from '@/lib/api'

// usePolling runs `fetch` immediately and then on an interval, exposing the
// last successful value plus the last error. It never throws: failures land
// in `error` so the UI can keep showing stale data.
export function usePolling<T>(fetcher: () => Promise<T>, intervalMs: number) {
  const [data, setData] = useState<T | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [updatedAt, setUpdatedAt] = useState<Date | null>(null)
  const fetcherRef = useRef(fetcher)

  // Track the latest fetcher without writing a ref during render.
  useEffect(() => {
    fetcherRef.current = fetcher
  }, [fetcher])

  const refresh = useCallback(async () => {
    try {
      const value = await fetcherRef.current()
      setData(value)
      setError(null)
      setUpdatedAt(new Date())
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    }
  }, [])

  useEffect(() => {
    void refresh()
    const id = setInterval(() => void refresh(), intervalMs)
    return () => clearInterval(id)
  }, [refresh, intervalMs])

  return { data, error, updatedAt, refresh }
}

// runAction executes a mutation and reports failures as a message string.
export async function runAction(
  action: () => Promise<unknown>,
): Promise<{ ok: true } | { ok: false; message: string }> {
  try {
    await action()
    return { ok: true }
  } catch (err) {
    if (err instanceof ApiError) return { ok: false, message: err.message }
    return { ok: false, message: err instanceof Error ? err.message : String(err) }
  }
}

export { api }
