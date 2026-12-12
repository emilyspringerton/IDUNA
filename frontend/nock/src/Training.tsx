import { useCallback, useEffect, useState } from 'react'

// Training.tsx -- AI training launched from the back end (SHANKPIT Dec 9 plan, section 13). Request a run for a game, watch it
// (status, generation, heartbeat, metrics, the checkpoints it pushed), stop it; and mint / revoke the 48-hour training token
// that the Colab worker cell takes as its one secret. Backed by /admin/nock/api/training (internal/training).
//
// Colab cannot accept connections, so nothing here starts a machine: a queued run waits until a worker cell holding a live
// token claims it. One run per game at a time; a run whose worker stops reporting for 15 minutes is marked failed.

const BASE = '/admin/nock/api/training'

type Game = { slug: string; checkpoints_write_perm: string }
type Push = { id: number; token_id: string; job_id: number; game: string; checkpoint_id: number; created_at: string }
type Job = {
  id: number
  game: string
  config: Record<string, unknown>
  seed: number
  max_minutes: number
  status: 'queued' | 'running' | 'succeeded' | 'failed' | 'cancelled'
  requested_by: string
  token_id?: string
  worker?: string
  generation: number
  metrics: Record<string, unknown>
  error?: string
  cancel_requested: boolean
  created_at: string
  claimed_at?: string
  heartbeat_at?: string
  finished_at?: string
  pushes?: Push[]
}
type Token = {
  id: string
  label: string
  minted_by: string
  created_at: string
  expires_at: string
  revoked_at?: string
  last_used_at?: string
  pushes: number
  active: boolean
}

async function call<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const res = await fetch(BASE + path, {
    credentials: 'include',
    ...opts,
    headers: opts.body ? { 'Content-Type': 'application/json' } : undefined,
  })
  if (!res.ok) {
    let msg = res.statusText
    try {
      const j = await res.json()
      msg = j.error || j.message || msg
    } catch {
      /* not JSON */
    }
    throw new Error(`${res.status}: ${msg}`)
  }
  return (await res.json()) as T
}

function ago(iso?: string): string {
  if (!iso) return '—'
  const s = Math.round((Date.now() - new Date(iso).getTime()) / 1000)
  if (s < 0) return 'in ' + until(iso)
  if (s < 60) return `${s}s ago`
  if (s < 3600) return `${Math.round(s / 60)}m ago`
  if (s < 86400) return `${Math.round(s / 3600)}h ago`
  return `${Math.round(s / 86400)}d ago`
}

function until(iso: string): string {
  const s = Math.round((new Date(iso).getTime() - Date.now()) / 1000)
  if (s <= 0) return 'expired'
  if (s < 3600) return `${Math.floor(s / 60)}m`
  return `${Math.floor(s / 3600)}h ${Math.floor((s % 3600) / 60)}m`
}

// Starting config per game: the keys the worker's adapter maps onto that game's trainer flags (scripts/colab_worker.py).
const CONFIG_DEFAULTS: Record<string, Record<string, unknown>> = {
  brawlpit: { total_timesteps: 200000, save_freq: 20000 },
  shankpit: { total_timesteps: 409600, save_freq: 20000, max_episode_steps: 1000 },
  d2: { generations: 50, timesteps: 4096, save_freq: 5 },
  gfd: { generations: 50, timesteps: 8192, save_freq: 5 },
}

const STATUS_CLASS: Record<Job['status'], string> = {
  queued: 'badge badge-ghost',
  running: 'badge badge-info',
  succeeded: 'badge badge-success',
  failed: 'badge badge-error',
  cancelled: 'badge badge-warning',
}

export default function Training() {
  const [games, setGames] = useState<Game[]>([])
  const [jobs, setJobs] = useState<Job[] | null>(null)
  const [tokens, setTokens] = useState<Token[] | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const [open, setOpen] = useState<Job | null>(null)
  const [minted, setMinted] = useState<{ token: Token; access_token: string } | null>(null)
  const [label, setLabel] = useState('')
  const [game, setGame] = useState('d2')
  const [config, setConfig] = useState(JSON.stringify(CONFIG_DEFAULTS.d2, null, 2))
  const [seed, setSeed] = useState('0')
  const [maxMinutes, setMaxMinutes] = useState('0')

  const refresh = useCallback(async () => {
    try {
      const [j, t] = await Promise.all([call<{ jobs: Job[] }>('/jobs'), call<{ tokens: Token[] }>('/tokens')])
      setJobs(j.jobs)
      setTokens(t.tokens)
      setError(null)
    } catch (e) {
      setError(String(e))
    }
  }, [])

  useEffect(() => {
    call<{ games: Game[] }>('/games').then((g) => setGames(g.games)).catch((e) => setError(String(e)))
    refresh()
    const t = setInterval(refresh, 10000)
    return () => clearInterval(t)
  }, [refresh])

  // The list rows carry no pushes, so the detail panel always shows the job fetched on its own.
  const [openId, setOpenId] = useState<number | null>(null)
  useEffect(() => {
    if (openId === null) return
    call<Job>(`/jobs/${openId}`).then(setOpen).catch((e) => setError(String(e)))
  }, [openId, jobs])

  const act = async (fn: () => Promise<unknown>) => {
    setBusy(true)
    try {
      await fn()
      await refresh()
    } catch (e) {
      setError(String(e))
    } finally {
      setBusy(false)
    }
  }

  const pickGame = (g: string) => {
    setGame(g)
    setConfig(JSON.stringify(CONFIG_DEFAULTS[g] ?? {}, null, 2))
  }

  const requestRun = () =>
    act(async () => {
      let cfg: unknown
      try {
        cfg = JSON.parse(config || '{}')
      } catch {
        throw new Error('config is not valid JSON')
      }
      await call('/jobs', {
        method: 'POST',
        body: JSON.stringify({ game, config: cfg, seed: Number(seed) || 0, max_minutes: Number(maxMinutes) || 0 }),
      })
    })

  const mint = () =>
    act(async () => {
      const r = await call<{ token: Token; access_token: string }>('/tokens', {
        method: 'POST',
        body: JSON.stringify({ label }),
      })
      setMinted(r)
      setLabel('')
    })

  const running = new Set((jobs ?? []).filter((j) => j.status === 'running').map((j) => j.game))

  return (
    <div className="ai-opponents training-tab">
      <div className="ai-opponents-header">
        <h2>AI Training</h2>
        <p className="hint">
          Request a training run here; a Colab worker cell holding a live training token claims it, runs that game's league, pushes
          each generation to the game's registry (AI Opponents tab) and reports back. One run per game at a time. A run whose
          worker stops reporting for 15 minutes is marked failed — start a new cell and it resumes from the registry.
        </p>
        {error && <span className="error">{error}</span>}
      </div>

      <section className="card bg-base-200 p-4 mb-4">
        <h3 className="font-bold mb-2">Training token</h3>
        <p className="hint">
          One token, 48 hours, every training game. It can push checkpoints and work this queue, nothing else: not the back office, the
          IAM or player data. Paste it into the Colab worker cell as its one secret. Every push is logged against it; revoke stops it
          at once.
        </p>
        <div className="flex gap-2 items-center mt-2">
          <input className="input input-sm input-bordered" placeholder="label (optional, e.g. colab-emily)" value={label}
            onChange={(e) => setLabel(e.target.value)} maxLength={120} />
          <button type="button" className="btn btn-sm btn-primary" disabled={busy} onClick={mint}>Mint training token</button>
        </div>
        {minted && (
          <div className="alert alert-warning mt-3 flex-col items-start">
            <div>
              Token <code>{minted.token.id}</code> — shown once, expires in {until(minted.token.expires_at)}. Copy it now.
            </div>
            <textarea className="textarea textarea-bordered w-full font-mono text-xs" rows={3} readOnly value={minted.access_token}
              onFocus={(e) => e.currentTarget.select()} />
            <div className="flex gap-2">
              <button type="button" className="btn btn-xs" onClick={() => navigator.clipboard?.writeText(minted.access_token)}>Copy</button>
              <button type="button" className="btn btn-xs btn-ghost" onClick={() => setMinted(null)}>Hide</button>
            </div>
          </div>
        )}
        {tokens && tokens.length > 0 && (
          <table className="checkpoint-table mt-3">
            <thead>
              <tr><th>Token</th><th>Label</th><th>Minted by</th><th>Expires</th><th>Last used</th><th>Pushes</th><th></th></tr>
            </thead>
            <tbody>
              {tokens.map((t) => (
                <tr key={t.id} className={t.active ? '' : 'disabled-checkpoint-row'}>
                  <td><code>{t.id.slice(0, 8)}</code></td>
                  <td>{t.label || '—'}</td>
                  <td>{t.minted_by}</td>
                  <td>{t.revoked_at ? `revoked ${ago(t.revoked_at)}` : t.active ? `in ${until(t.expires_at)}` : 'expired'}</td>
                  <td>{ago(t.last_used_at)}</td>
                  <td>{t.pushes}</td>
                  <td>
                    {t.active && (
                      <button type="button" className="btn btn-xs btn-error" disabled={busy}
                        onClick={() => confirm(`Revoke token ${t.id.slice(0, 8)}? Its worker stops at once and its running job fails.`) &&
                          act(() => call(`/tokens/${t.id}/revoke`, { method: 'POST' }))}>Revoke</button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </section>

      <section className="card bg-base-200 p-4 mb-4">
        <h3 className="font-bold mb-2">Request a run</h3>
        <div className="flex flex-wrap gap-3 items-end">
          <label className="flex flex-col text-sm">Game
            <select className="select select-sm select-bordered" value={game} onChange={(e) => pickGame(e.target.value)}>
              {games.map((g) => <option key={g.slug} value={g.slug}>{g.slug}{running.has(g.slug) ? ' (running)' : ''}</option>)}
            </select>
          </label>
          <label className="flex flex-col text-sm">Seed
            <input className="input input-sm input-bordered w-24" value={seed} onChange={(e) => setSeed(e.target.value)} />
          </label>
          <label className="flex flex-col text-sm">Runtime cap (minutes, 0 = none)
            <input className="input input-sm input-bordered w-24" value={maxMinutes} onChange={(e) => setMaxMinutes(e.target.value)} />
          </label>
          <button type="button" className="btn btn-sm btn-primary" disabled={busy} onClick={requestRun}>Request run</button>
        </div>
        <label className="flex flex-col text-sm mt-2">Config (JSON; the worker maps it onto the trainer's flags)
          <textarea className="textarea textarea-bordered font-mono text-xs" rows={4} value={config} onChange={(e) => setConfig(e.target.value)} />
        </label>
      </section>

      <section>
        <h3 className="font-bold mb-2">Runs</h3>
        {jobs === null ? (
          <p className="hint">Loading…</p>
        ) : jobs.length === 0 ? (
          <p className="hint">No runs yet.</p>
        ) : (
          <table className="checkpoint-table">
            <thead>
              <tr><th>#</th><th>Game</th><th>Status</th><th>Gen</th><th>Heartbeat</th><th>Worker</th><th>Requested</th><th></th></tr>
            </thead>
            <tbody>
              {jobs.map((j) => (
                <tr key={j.id} onClick={() => setOpenId(j.id)} style={{ cursor: 'pointer' }} className={openId === j.id ? 'active-opponent-row' : ''}>
                  <td>{j.id}</td>
                  <td>{j.game}</td>
                  <td>
                    <span className={STATUS_CLASS[j.status]}>{j.status}</span>
                    {j.cancel_requested && j.status === 'running' && <span className="hint"> stopping…</span>}
                  </td>
                  <td>{j.generation}</td>
                  <td>{j.status === 'running' ? ago(j.heartbeat_at) : '—'}</td>
                  <td>{j.worker || '—'}</td>
                  <td>{ago(j.created_at)} by {j.requested_by}</td>
                  <td>
                    {(j.status === 'queued' || (j.status === 'running' && !j.cancel_requested)) && (
                      <button type="button" className="btn btn-xs" disabled={busy}
                        onClick={(e) => { e.stopPropagation(); act(() => call(`/jobs/${j.id}/cancel`, { method: 'POST' })) }}>
                        {j.status === 'queued' ? 'Cancel' : 'Stop'}
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </section>

      {open && open.id === openId && (
        <section className="card bg-base-200 p-4 mt-4">
          <div className="flex justify-between">
            <h3 className="font-bold">Run #{open.id} — {open.game}</h3>
            <button type="button" className="btn btn-xs btn-ghost" onClick={() => setOpenId(null)}>Close</button>
          </div>
          {open.error && <p className="error">{open.error}</p>}
          <p className="hint">
            seed {open.seed} · cap {open.max_minutes ? `${open.max_minutes} min` : 'none'} · claimed {ago(open.claimed_at)} ·
            finished {ago(open.finished_at)} · token {open.token_id ? open.token_id.slice(0, 8) : '—'}
          </p>
          <div className="grid grid-cols-2 gap-3">
            <div><div className="text-sm font-bold">Config</div><pre className="text-xs">{JSON.stringify(open.config, null, 2)}</pre></div>
            <div><div className="text-sm font-bold">Last metrics</div><pre className="text-xs">{JSON.stringify(open.metrics, null, 2)}</pre></div>
          </div>
          <div className="text-sm font-bold mt-2">Checkpoints pushed ({open.pushes?.length ?? 0})</div>
          {open.pushes && open.pushes.length > 0 ? (
            <ul className="text-xs">
              {open.pushes.map((p) => <li key={p.id}>checkpoint #{p.checkpoint_id} · {ago(p.created_at)}</li>)}
            </ul>
          ) : (
            <p className="hint">None yet — they appear in this game's AI Opponents tab too.</p>
          )}
        </section>
      )}
    </div>
  )
}
