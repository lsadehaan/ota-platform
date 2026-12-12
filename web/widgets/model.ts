// Campaign globe: API types (docs/campaign-globe.md), outcome labels and the
// colour of a map cell. No framework: used by the custom element and the
// console page alike.

export const OUTCOMES = [
  "not_started",
  "waiting",
  "done",
  "not_delivered",
  "refused",
  "no_reply",
  "other_failed",
  "skipped",
] as const
export type Outcome = (typeof OUTCOMES)[number]
export type Counts = number[] // one per OUTCOMES entry

export const O = Object.fromEntries(OUTCOMES.map((o, i) => [o, i])) as Record<Outcome, number>

export const OUTCOME_LABEL: Record<Outcome, string> = {
  done: "done",
  waiting: "sent, waiting for reply",
  not_delivered: "phone off or out of coverage",
  refused: "SIM refused the command",
  no_reply: "no reply from SIM",
  other_failed: "failed before reaching the phone",
  skipped: "skipped",
  not_started: "not started",
}

/** Colours of the shared lab tokens (lab-tokens.css): WebGL needs the values, the element reads the tokens when set. */
export const OUTCOME_COLOR: Record<Outcome, string> = {
  done: "#34e0a1",
  waiting: "#46d9ff",
  not_delivered: "#ffb547",
  refused: "#ff5c70",
  no_reply: "#b9afff",
  other_failed: "#ff8ad8",
  skipped: "#3a4a60",
  not_started: "#2a5a70",
}

/** Failure kinds, worst first: a cell with several problems takes the first colour. */
export const FAILURES: Outcome[] = ["refused", "no_reply", "not_delivered", "other_failed"]

export interface GlobeCampaign {
  id: string
  name: string
  status: string
}

export interface IssueSpec {
  lat: number
  lon: number
  radius_km: number
  outcome: Outcome
  rate: number
  card_type?: string
  added_at?: string
}

export interface Simulation {
  id: string
  name: string
  simulated: true
  status: "generating" | "running" | "paused" | "completed" | "failed"
  sims: number
  rate_per_sec: number
  sent: number
  settled: number
  issues: IssueSpec[]
  error: string
  created_by: string
  created_at: string
  started_at: string | null
  completed_at: string | null
}

export interface GlobeSummary {
  simulated: boolean
  outcomes: Outcome[]
  totals: Counts
  unlocated: Counts
  sims: number
  settled: number
  rate_per_sec: number
  eta_seconds: number | null
  cursor: number
  levels: number[]
  max_cells: number
  campaign?: GlobeCampaign
  simulation?: Simulation
}

/** [token, lat, lon, n0 ... n7] */
export type CellRow = [string, number, number, ...number[]]

export interface CellsResult {
  simulated: boolean
  level: number
  since: number
  cursor: number
  cells: CellRow[]
  query_ms: number
}

export interface Shared {
  attribute: "region" | "switch" | "radio_cell" | "card_type"
  value: string
  sims: number
  share: number
}

export interface Issue {
  id: string
  kind: "area" | "region"
  outcome: Outcome
  label: string
  region: string
  lat: number
  lon: number
  radius_km: number
  cells: string[]
  sims: number
  failures: number
  rate: number
  baseline: number
  ratio: number
  p: number
  first_seen: string
  shared: Shared[]
}

export interface IssuesResult {
  simulated: boolean
  settled: number
  baseline: Record<string, number>
  thresholds: { min_settled: number; min_failures: number; min_ratio: number; alpha: number }
  issues: Issue[]
  query_ms: number
}

export interface CellSIM {
  id: string
  iccid: string
  msisdn: string
  outcome: Outcome
  located_by: "radio_cell" | "switch" | ""
  lat: number
  lon: number
  region: string
  switch: string
  radio_cell: string
  card_type: string
}

export interface LocationTables {
  switches: number
  regions: number
  switches_imported_at: string | null
  cells: number
  cells_imported_at: string | null
}

export interface ImportResult {
  rows: number
  error_count: number
  errors: string[]
}

// ---- colour of a cell ----

export function settled(c: Counts): number {
  return c[O.done] + c[O.not_delivered] + c[O.refused] + c[O.no_reply] + c[O.other_failed]
}

export function total(c: Counts): number {
  return c.reduce((a, b) => a + b, 0)
}

/** Campaign-wide rate of each failure kind among settled SIMs. */
export function baselineRates(totals: Counts): Record<string, number> {
  const n = settled(totals)
  const out: Record<string, number> = {}
  for (const f of FAILURES) out[f] = n > 0 ? totals[O[f]] / n : 0
  return out
}

/**
 * The colour of a cell: its worst failure kind when that kind is clearly
 * above the campaign rate (at least 2.5 times, 2 points more and three
 * standard deviations above what the rate predicts, so that small cells do
 * not light up by chance), otherwise what most of its SIMs are doing.
 */
export function cellOutcome(c: Counts, base: Record<string, number>): Outcome {
  const n = settled(c)
  if (n > 0) {
    for (const f of FAILURES) {
      const x = c[O[f]]
      const expected = n * Math.max(base[f], 1e-4)
      if (x >= 4 && x / n >= Math.max(2.5 * base[f], base[f] + 0.02) && x - expected >= 3 * Math.sqrt(expected)) return f
    }
  }
  const waiting = c[O.waiting]
  const done = c[O.done]
  const notStarted = c[O.not_started]
  if (waiting > done && waiting >= notStarted) return "waiting"
  if (n > 0 && n >= notStarted) return "done"
  if (notStarted > 0) return "not_started"
  return c[O.skipped] > 0 ? "skipped" : "done"
}

export function hexToRgb(hex: string): [number, number, number] {
  const v = parseInt(hex.slice(1), 16)
  return [((v >> 16) & 255) / 255, ((v >> 8) & 255) / 255, (v & 255) / 255]
}

/** Average edge of a grid cell at level, in radians (S2 average edge metric). */
export function cellEdgeRad(level: number): number {
  return 1.459213746386106 * Math.pow(2, -level)
}

export const fmt = new Intl.NumberFormat("en-US")
export const pct = (v: number, digits = 1) => `${(v * 100).toFixed(digits)}%`

export function duration(seconds: number): string {
  if (seconds < 90) return `${Math.round(seconds)} s`
  const m = Math.round(seconds / 60)
  if (m < 90) return `${m} min`
  const h = Math.floor(m / 60)
  return `${h} h ${m % 60} min`
}

export function ago(iso: string): string {
  const s = (Date.now() - Date.parse(iso)) / 1000
  if (s < 60) return "just now"
  return `${duration(s)} ago`
}
