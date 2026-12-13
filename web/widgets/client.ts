// HTTP client of the OTA widgets. Every URL is relative to the API base
// (common.ts: apiBase), so the elements work behind a reverse proxy under any
// base path.

import type { CellSIM, CellsResult, GlobeSummary, IssuesResult, Outcome } from "./model"

export interface GlobeSource {
  kind: "campaign" | "simulation"
  id: string
}

export class ApiFailure extends Error {
  constructor(
    readonly status: number,
    message: string
  ) {
    super(message)
  }
}

export class GlobeClient {
  constructor(
    private base: URL,
    private authorization: () => string | null
  ) {}

  private async get<T>(path: string, params?: Record<string, string>): Promise<T> {
    const url = new URL(path, this.base)
    if (params) for (const [k, v] of Object.entries(params)) url.searchParams.set(k, v)
    const headers: Record<string, string> = { Accept: "application/json" }
    const auth = this.authorization()
    if (auth) headers.Authorization = auth
    let res: Response
    try {
      res = await fetch(url, { headers, credentials: "same-origin" })
    } catch {
      throw new ApiFailure(0, "The OTA engine could not be reached.")
    }
    const text = await res.text()
    let json: any = null
    try {
      json = text ? JSON.parse(text) : null
    } catch {
      // not JSON
    }
    if (!res.ok) throw new ApiFailure(res.status, json?.error || `Request failed (${res.status}).`)
    return json as T
  }

  private path(s: GlobeSource, rest: string): string {
    const kind = s.kind === "campaign" ? "campaigns" : "simulations"
    return `${kind}/${encodeURIComponent(s.id)}/globe${rest}`
  }

  summary(s: GlobeSource) {
    return this.get<{ data: GlobeSummary }>(this.path(s, "")).then((r) => r.data)
  }

  cells(s: GlobeSource, q: { level: number; lat: number; lon: number; radius: number; since: number }) {
    const p: Record<string, string> = {
      level: String(q.level),
      lat: q.lat.toFixed(4),
      lon: q.lon.toFixed(4),
      radius: q.radius.toFixed(3),
    }
    if (q.since) p.since = String(q.since)
    return this.get<{ data: CellsResult }>(this.path(s, "/cells"), p).then((r) => r.data)
  }

  /** The newest running campaign, else the newest campaign; null when there is none. */
  async latestCampaign(): Promise<{ id: string; name: string; status: string } | null> {
    for (const status of ["running", ""]) {
      const p: Record<string, string> = { page_size: "1" }
      if (status) p.status = status
      const r = await this.get<{ data: { id: string; name: string; status: string }[] }>("campaigns", p)
      if (r.data?.length) return r.data[0]
    }
    return null
  }

  issues(s: GlobeSource) {
    return this.get<{ data: IssuesResult }>(this.path(s, "/issues")).then((r) => r.data)
  }

  cellSIMs(s: GlobeSource, cell: string, outcome: Outcome | "", page: number) {
    const p: Record<string, string> = { page: String(page), page_size: "25" }
    if (outcome) p.outcome = outcome
    return this.get<{ data: CellSIM[]; total: number; total_pages: number }>(
      this.path(s, `/cells/${encodeURIComponent(cell)}/sims`),
      p
    )
  }
}
