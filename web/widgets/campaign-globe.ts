// <idnteq-campaign-globe>: the campaign globe as a framework-free custom
// element. The OTA console uses it on its globe page; other apps load
// /ui/widgets.js and place the element on their own pages.
//
//   <idnteq-campaign-globe campaign="UUID"></idnteq-campaign-globe>
//   <idnteq-campaign-globe simulation="UUID"></idnteq-campaign-globe>
//
// Attributes
//   campaign, simulation  what to show (one of them)
//   api-base              base URL of the OTA API v1, absolute or relative to
//                         the page; default ../api/v1/ next to widgets.js
//   sim-link              link of a SIM in a real campaign, {id} is replaced
//                         by the card id (no link when absent)
//   cell-px               smallest cell width in pixels before the next finer
//                         level is asked for (default 4.5; smaller = more cells)
// Properties
//   authorization         Authorization header value, e.g. "Bearer ota_..."
//                         (absent: the request carries the site's cookies,
//                         for a proxy that adds the identity)
// Methods
//   focusIssue(id), showWorld()
// Events (bubble, composed)
//   globe-summary  detail: GlobeSummary          on every summary
//   globe-issues   detail: IssuesResult          on every issue search
//   globe-cell     detail: {token, lat, lon, level, counts}  a cell opened
//   globe-error    detail: {status, message}
//
// The look comes only from the shared lab tokens (--c-*, --f-*, --fs-*, ...)
// set by the host page; the fallbacks are the same values.

import { feature } from "topojson-client"
import type { GeoPermissibleObjects } from "d3-geo"
import land110 from "world-atlas/land-110m.json"
import { GlobeRenderer, type CellPoint, type View } from "./renderer"
import { ApiFailure, GlobeClient, type GlobeSource } from "./client"
import {
  ago,
  baselineRates,
  cellEdgeRad,
  cellOutcome,
  duration,
  FAILURES,
  fmt,
  hexToRgb,
  O,
  OUTCOME_COLOR,
  OUTCOME_LABEL,
  OUTCOMES,
  pct,
  settled,
  total,
  type CellSIM,
  type Counts,
  type GlobeSummary,
  type Issue,
  type IssuesResult,
  type Outcome,
} from "./model"

const LEVELS = [2, 4, 6, 8, 10, 12]
const MAX_ZOOM = 160
const POLL_CELLS = 2000
const POLL_SUMMARY = 2000
const POLL_ISSUES = 5000
const HOME: View = { lat: 12, lon: -40, zoom: 1 }
const LEGEND: Outcome[] = ["done", "waiting", "not_delivered", "refused", "no_reply", "other_failed", "skipped"]
const SHARED_LABEL: Record<string, string> = {
  radio_cell: "radio cell",
  switch: "serving switch",
  card_type: "card type",
  region: "region",
}

const CSS = `
:host { display: block; position: relative; color: var(--c-text, #e8f0fa); font-family: var(--f-body, "IBM Plex Sans", system-ui, sans-serif); font-size: var(--fs-body, 13px); }
* { box-sizing: border-box; }
a { color: var(--c-accent, #46d9ff); text-decoration: none; }
a:hover { color: var(--c-accent-2, #9bebff); }
button { font: inherit; }
:focus-visible { outline: none; box-shadow: var(--focus-ring, 0 0 0 2px #060a12, 0 0 0 4px #46d9ff); border-radius: 4px; }
.num { font-family: var(--f-mono, "JetBrains Mono", monospace); font-variant-numeric: tabular-nums; }
.muted { color: var(--c-text-2, #93a7c2); }
.faint { color: var(--c-text-3, #5f7799); }
.label { font-size: var(--fs-small, 12px); color: var(--c-text-2, #93a7c2); }
.cap { font-family: var(--f-mono, monospace); font-size: var(--fs-tiny, 11px); letter-spacing: 0.1em; text-transform: uppercase; }
.wrap { display: flex; gap: 20px; align-items: stretch; }
:host([data-narrow]) .wrap { flex-direction: column; }
.col { flex: 1 1 540px; min-width: 300px; display: flex; flex-direction: column; gap: var(--s-2, 8px); }
.side { flex: 0 1 380px; min-width: 280px; display: flex; flex-direction: column; gap: 14px; }
.crumbs { display: flex; gap: var(--s-2, 8px); align-items: center; font-family: var(--f-mono, monospace); font-size: var(--fs-tiny, 11px); color: var(--c-text-2, #93a7c2); }
.crumbs button { all: unset; cursor: pointer; color: var(--c-accent, #46d9ff); }
.crumbs .hint { margin-left: auto; color: var(--c-text-3, #5f7799); }
.stage { position: relative; width: 100%; aspect-ratio: 1 / 1; max-height: var(--globe-max-height, 72vh); min-height: 320px; touch-action: none; cursor: grab; user-select: none; }
.stage.dragging { cursor: grabbing; }
.stage canvas, .stage svg { position: absolute; inset: 0; width: 100%; height: 100%; }
.stage svg { pointer-events: none; overflow: visible; }
.pulse { animation: pulse var(--t-pulse, 2.4s) ease-in-out infinite; }
@keyframes pulse { 0%, 100% { opacity: 0.35; } 50% { opacity: 1; } }
@media (prefers-reduced-motion: reduce) { .pulse { animation: none; } }
.zoom { position: absolute; right: 0; top: 0; display: flex; flex-direction: column; gap: 4px; }
.btn { display: inline-flex; align-items: center; justify-content: center; gap: 6px; background: transparent; color: var(--c-text, #e8f0fa); border: 1px solid var(--c-line-2, #2a3c5c); border-radius: var(--r-pill, 999px); padding: 4px 12px; font-size: var(--fs-small, 12px); cursor: pointer; transition: border-color var(--t-fast, 120ms), color var(--t-fast, 120ms); }
.btn:hover:not(:disabled) { border-color: var(--c-accent, #46d9ff); color: var(--c-accent-2, #9bebff); }
.btn:disabled { opacity: 0.45; cursor: default; }
.zoom .btn { width: 30px; height: 30px; padding: 0; }
.overlay-msg { position: absolute; inset: 0; display: flex; align-items: center; justify-content: center; text-align: center; padding: 40px; color: var(--c-text-2, #93a7c2); pointer-events: none; }
.error { color: var(--c-crit-2, #ff8a99); font-size: var(--fs-small, 12px); }
.band { display: flex; gap: var(--s-3, 12px); align-items: baseline; border: 1px solid var(--c-warn, #ffb547); background: var(--c-warn-bg, #2a1e08); color: var(--c-warn, #ffb547); border-radius: var(--r-tile, 10px); padding: var(--s-2, 8px) var(--s-3, 12px); font-size: var(--fs-small, 12px); }
.band b { font-family: var(--f-mono, monospace); letter-spacing: var(--ls-label, 0.12em); text-transform: uppercase; }
.ring { display: flex; gap: 14px; align-items: center; }
.ring svg { width: 100px; height: 100px; flex: none; }
.big { font-family: var(--f-display, "Sora", system-ui, sans-serif); font-size: var(--fs-stat, 24px); }
.legend { display: flex; flex-direction: column; gap: 7px; }
.row { display: flex; justify-content: space-between; gap: var(--s-3, 12px); }
.row.dim { color: var(--c-text-3, #5f7799); }
.issues { border: 1px solid #3a1a22; border-radius: var(--r-tile, 10px); padding: 12px; background: #140a0e; display: flex; flex-direction: column; gap: 6px; }
.issues.calm { border-color: var(--c-line, #1a2740); background: var(--c-well, #08101c); }
.issues .cap { color: var(--c-crit-2, #ff8a99); }
.issues.calm .cap { color: var(--c-text-3, #5f7799); }
.issue { all: unset; display: flex; flex-direction: column; gap: 3px; cursor: pointer; padding: 6px 0; border-top: 1px solid #3a1a22; }
.issue:first-of-type { border-top: 0; }
.issue:hover .t, .issue.on .t { color: var(--c-crit-2, #ff8a99); }
.issue .s { font-size: var(--fs-small, 12px); color: var(--c-text-2, #93a7c2); }
.card { background: var(--c-panel-solid, #0b1220); border: 1px solid var(--c-line, #1a2740); border-radius: var(--r-card, 12px); padding: var(--s-4, 16px); display: flex; flex-direction: column; gap: 8px; }
.card .head { display: flex; justify-content: space-between; align-items: center; }
select { background: var(--c-well, #08101c); color: var(--c-text, #e8f0fa); border: 1px solid var(--c-line-2, #2a3c5c); border-radius: 8px; padding: 5px 8px; font: inherit; font-size: var(--fs-small, 12px); }
table { width: 100%; border-collapse: collapse; font-size: var(--fs-small, 12px); }
th { text-align: left; font-weight: 500; color: var(--c-text-3, #5f7799); padding: 4px 6px; border-bottom: 1px solid var(--c-line, #1a2740); }
td { padding: 4px 6px; border-bottom: 1px solid var(--c-line, #1a2740); vertical-align: top; }
.pager { display: flex; gap: 8px; align-items: center; }
.sims { max-height: 300px; overflow: auto; }
td.num { white-space: nowrap; }
`

const esc = (s: unknown) =>
  String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]!)

/** The finest level whose cells are still at least minPx wide. */
function levelFor(radiusPx: number, minPx: number): number {
  let best = LEVELS[0]
  for (const l of LEVELS) if (cellEdgeRad(l) * radiusPx >= minPx) best = l
  return best
}

/** The zoom at which an area of radius km fills about a fifth of the globe's height. */
function zoomForRadius(km: number): number {
  return Math.min(MAX_ZOOM, Math.max(1.2, 0.22 / (Math.max(km, 5) / 6371)))
}

function landOf(topo: any): GeoPermissibleObjects {
  return feature(topo, topo.objects.land) as unknown as GeoPermissibleObjects
}

let fineLand: Promise<GeoPermissibleObjects | null> | null = null

/** The detailed coastline ships next to widgets.js; it loads once, when first needed. */
function loadFineLand(): Promise<GeoPermissibleObjects | null> {
  if (!fineLand) {
    fineLand = fetch(new URL("land-50m.json", import.meta.url))
      .then((r) => (r.ok ? r.json() : null))
      .then((t) => (t ? landOf(t) : null))
      .catch(() => null)
  }
  return fineLand
}

interface OpenCell {
  token: string
  lat: number
  lon: number
  level: number
  counts: Counts
}

export class CampaignGlobe extends HTMLElement {
  static observedAttributes = ["campaign", "simulation", "api-base", "cell-px"]

  private root: ShadowRoot
  private renderer: GlobeRenderer | null = null
  private client: GlobeClient | null = null
  private source: GlobeSource | null = null
  private auth: string | null = null
  private view: View = { ...HOME }
  private cells = new Map<string, { lat: number; lon: number; counts: Counts }>()
  private level = 0
  private cursor = 0
  private viewKey = ""
  private loading = false
  private viewTimer = 0
  private timers: number[] = []
  private summary: GlobeSummary | null = null
  private issues: IssuesResult | null = null
  private selected: string | null = null
  private cell: OpenCell | null = null
  private cellOutcomeFilter: Outcome | "" = ""
  private cellPage = 1
  private cellSIMs: { data: CellSIM[]; total: number; total_pages: number } | null = null
  private error: string | null = null
  private drag: { x: number; y: number; lat: number; lon: number; moved: boolean } | null = null
  private resize: ResizeObserver | null = null
  private generation = 0

  private el!: {
    stage: HTMLDivElement
    base: HTMLCanvasElement
    gl: HTMLCanvasElement
    overlay: SVGSVGElement
    msg: HTMLDivElement
    crumbs: HTMLDivElement
    status: HTMLDivElement
    top: HTMLDivElement
    issues: HTMLDivElement
    cell: HTMLDivElement
  }

  constructor() {
    super()
    this.root = this.attachShadow({ mode: "open" })
    this.root.innerHTML = `<style>${CSS}</style>
<div class="wrap">
  <div class="col">
    <div class="crumbs" data-part="crumbs"></div>
    <div class="stage" tabindex="0" role="application" aria-label="Globe of SIM areas coloured by outcome. Drag or use the arrow keys to turn it, plus and minus to zoom, click a cell to list its SIMs.">
      <canvas></canvas><canvas></canvas><svg aria-hidden="true"></svg>
      <div class="zoom">
        <button class="btn" data-zoom="1.6" aria-label="Zoom in">+</button>
        <button class="btn" data-zoom="0.625" aria-label="Zoom out">−</button>
        <button class="btn" data-zoom="home" aria-label="Show the whole globe">○</button>
      </div>
      <div class="overlay-msg" hidden></div>
    </div>
    <div class="crumbs" data-part="status" aria-live="polite"></div>
  </div>
  <div class="side">
    <div data-part="top"></div>
    <div data-part="issues"></div>
    <div data-part="cell"></div>
  </div>
</div>`
    const q = <T extends Element>(s: string) => this.root.querySelector(s) as T
    const canvases = this.root.querySelectorAll("canvas")
    this.el = {
      stage: q(".stage"),
      base: canvases[0],
      gl: canvases[1],
      overlay: q("svg"),
      msg: q(".overlay-msg"),
      crumbs: q('[data-part="crumbs"]'),
      status: q('[data-part="status"]'),
      top: q('[data-part="top"]'),
      issues: q('[data-part="issues"]'),
      cell: q('[data-part="cell"]'),
    }
    this.wire()
  }

  // ---- public API ----

  get authorization(): string | null {
    return this.auth
  }
  set authorization(v: string | null) {
    this.auth = v
    if (this.isConnected && this.renderer) this.scheduleRestart()
  }

  focusIssue(id: string) {
    const iss = this.issues?.issues.find((i) => i.id === id)
    if (!iss) return
    this.selected = id
    this.setView({ lat: iss.lat, lon: iss.lon, zoom: zoomForRadius(iss.radius_km) })
    this.renderIssues()
    this.renderCrumbs()
  }

  showWorld() {
    this.selected = null
    this.setView({ ...HOME })
    this.renderIssues()
    this.renderCrumbs()
  }

  // ---- lifecycle ----

  connectedCallback() {
    // A value set before the element was defined sits on the instance and hides the setter.
    if (Object.prototype.hasOwnProperty.call(this, "authorization")) {
      const v = (this as any).authorization as string | null
      delete (this as any).authorization
      this.auth = v
    }
    try {
      this.renderer = new GlobeRenderer(this.el.base, this.el.gl, () => this.drawOverlay())
    } catch (e) {
      this.showMessage(e instanceof Error ? e.message : String(e))
      return
    }
    ;(window as any).__globe = {
      stats: this.renderer.stats,
      renderer: this.renderer,
      cells: () => this.renderer?.cells.length ?? 0,
      view: () => this.view,
      setView: (v: View) => this.setView(v),
    }
    this.renderer.setLand(landOf(land110))
    loadFineLand().then((fine) => fine && this.renderer?.setLand(landOf(land110), fine))
    this.resize = new ResizeObserver(() => this.layout())
    this.resize.observe(this)
    this.resize.observe(this.el.stage)
    this.layout()
    this.scheduleRestart()
  }

  /** Starts on the next frame, so that properties set right after insertion count. */
  private restartFrame = 0
  private scheduleRestart() {
    cancelAnimationFrame(this.restartFrame)
    this.restartFrame = requestAnimationFrame(() => this.restart())
  }

  disconnectedCallback() {
    cancelAnimationFrame(this.restartFrame)
    this.stop()
    this.resize?.disconnect()
    this.renderer?.destroy()
    this.renderer = null
  }

  attributeChangedCallback() {
    if (this.isConnected && this.renderer) this.scheduleRestart()
  }

  private stop() {
    this.timers.forEach((t) => clearInterval(t))
    this.timers = []
    clearTimeout(this.viewTimer)
    this.generation++
  }

  private restart() {
    this.stop()
    const campaign = this.getAttribute("campaign")
    const simulation = this.getAttribute("simulation")
    this.source = campaign
      ? { kind: "campaign", id: campaign }
      : simulation
        ? { kind: "simulation", id: simulation }
        : null
    const baseAttr = this.getAttribute("api-base")
    const base = baseAttr ? new URL(baseAttr.endsWith("/") ? baseAttr : baseAttr + "/", document.baseURI) : new URL("../api/v1/", import.meta.url)
    this.client = new GlobeClient(base, () => this.auth)
    this.cells.clear()
    this.level = 0
    this.cursor = 0
    this.viewKey = ""
    this.loading = false
    this.reloadPending = false
    this.summary = null
    this.issues = null
    this.selected = null
    this.cell = null
    this.cellSIMs = null
    this.error = null
    this.renderer?.setCells([])
    this.renderAll()
    if (!this.source) {
      this.showMessage("No campaign chosen.")
      return
    }
    this.showMessage(null)
    const gen = this.generation
    const every = (ms: number, fn: () => void) => {
      fn()
      this.timers.push(window.setInterval(() => gen === this.generation && fn(), ms))
    }
    every(POLL_SUMMARY, () => this.loadSummary(gen))
    every(POLL_ISSUES, () => this.loadIssues(gen))
    this.timers.push(window.setInterval(() => this.loadCells(false, gen), POLL_CELLS))
    this.scheduleCells()
  }

  private layout() {
    const r = this.renderer
    if (!r) return
    this.toggleAttribute("data-narrow", this.clientWidth < 820)
    const w = this.el.stage.clientWidth
    const h = this.el.stage.clientHeight
    if (w > 0 && h > 0) {
      r.setSize(w, h, window.devicePixelRatio || 1)
      this.scheduleCells()
    }
  }

  // ---- loading ----

  private fail(e: unknown) {
    const status = e instanceof ApiFailure ? e.status : 0
    const message = e instanceof Error ? e.message : String(e)
    this.error = message
    this.dispatchEvent(new CustomEvent("globe-error", { detail: { status, message }, bubbles: true, composed: true }))
    this.renderTop()
  }

  private async loadSummary(gen: number) {
    if (!this.client || !this.source) return
    try {
      const s = await this.client.summary(this.source)
      if (gen !== this.generation) return
      const was = this.summary
      this.summary = s
      this.error = null
      this.renderTop()
      this.renderStatus()
      this.dispatchEvent(new CustomEvent("globe-summary", { detail: s, bubbles: true, composed: true }))
      if (!was || was.totals.join() !== s.totals.join()) this.redraw()
      if (s.cursor > this.cursor && this.viewKey) this.loadCells(false, gen)
    } catch (e) {
      if (gen === this.generation) this.fail(e)
    }
  }

  private async loadIssues(gen: number) {
    if (!this.client || !this.source) return
    try {
      const res = await this.client.issues(this.source)
      if (gen !== this.generation) return
      this.issues = res
      if (this.selected && !res.issues.some((i) => i.id === this.selected)) this.selected = null
      this.renderIssues()
      this.renderCrumbs()
      this.renderer?.draw()
      this.dispatchEvent(new CustomEvent("globe-issues", { detail: res, bubbles: true, composed: true }))
    } catch (e) {
      if (gen === this.generation) this.fail(e)
    }
  }

  private scheduleCells() {
    clearTimeout(this.viewTimer)
    const gen = this.generation
    this.viewTimer = window.setTimeout(() => this.loadCells(true, gen), 220)
  }

  /** A full answer when the view or level changed, otherwise the changes since the cursor. */
  private async loadCells(full: boolean, gen: number) {
    const r = this.renderer
    if (!r || !this.client || !this.source || this.el.stage.clientWidth === 0) return
    if (this.loading) {
      // the view changed while an answer was on its way: ask again when it is in
      this.reloadPending ||= full
      return
    }
    const minPx = Number(this.getAttribute("cell-px")) || 4.5
    const wanted = levelFor(r.radius(), minPx)
    const radius = Math.min(90, r.visibleRadius() * 1.15 + 2)
    const key = `${wanted}:${this.view.lat.toFixed(1)}:${this.view.lon.toFixed(1)}:${radius.toFixed(1)}`
    if (key !== this.viewKey) full = true
    this.loading = true
    const t0 = performance.now()
    try {
      const res = await this.client.cells(this.source, {
        level: wanted,
        lat: this.view.lat,
        lon: this.view.lon,
        radius,
        since: full ? 0 : this.cursor,
      })
      if (gen !== this.generation) return
      if (full) this.cells.clear()
      for (const row of res.cells) {
        const [token, lat, lon, ...counts] = row
        if (total(counts) === 0) this.cells.delete(token)
        else this.cells.set(token, { lat, lon, counts })
      }
      this.level = res.level
      this.cursor = res.cursor
      this.viewKey = key
      this.lastQuery = { ms: res.query_ms, fetch: performance.now() - t0 }
      if (full || res.cells.length > 0) this.redraw()
      this.renderStatus()
      this.renderCrumbs()
    } catch (e) {
      if (gen === this.generation) this.fail(e)
    } finally {
      if (gen === this.generation) {
        this.loading = false
        if (this.reloadPending) {
          this.reloadPending = false
          this.loadCells(true, gen)
        }
      }
    }
  }

  private reloadPending = false
  private lastQuery: { ms: number; fetch: number } | null = null

  private async loadCellSIMs() {
    const c = this.cell
    if (!c || !this.client || !this.source) return
    const gen = this.generation
    try {
      const res = await this.client.cellSIMs(this.source, c.token, this.cellOutcomeFilter, this.cellPage)
      if (gen !== this.generation || this.cell !== c) return
      this.cellSIMs = res
      this.renderCell()
    } catch (e) {
      this.fail(e)
    }
  }

  // ---- drawing ----

  private redraw() {
    const r = this.renderer
    if (!r) return
    const base = baselineRates(this.summary?.totals ?? [0, 0, 0, 0, 0, 0, 0, 0])
    let max = 1
    this.cells.forEach((c) => {
      max = Math.max(max, total(c.counts))
    })
    const size = cellEdgeRad(this.level) * 0.95
    const logMax = Math.log10(max + 1)
    const pts: CellPoint[] = []
    this.cells.forEach((c, token) => {
      const n = total(c.counts)
      if (n === 0) return
      const o = cellOutcome(c.counts, base)
      const failure = FAILURES.includes(o)
      pts.push({
        token,
        lat: c.lat,
        lon: c.lon,
        color: hexToRgb(OUTCOME_COLOR[o]),
        size: failure ? size * 2 : size,
        strength: failure ? 1 : 0.35 + 0.65 * (Math.log10(n + 1) / logMax),
      })
    })
    pts.sort((a, b) => a.strength - b.strength) // failures on top
    r.setCells(pts)
  }

  private setView(v: View) {
    this.view = {
      lat: Math.max(-85, Math.min(85, v.lat)),
      lon: ((((v.lon + 180) % 360) + 360) % 360) - 180,
      zoom: Math.min(MAX_ZOOM, Math.max(1, v.zoom)),
    }
    this.renderer?.setView(this.view)
    this.scheduleCells()
  }

  /** Issue rings and the callout of the selected issue, redrawn with every frame. */
  private drawOverlay() {
    const r = this.renderer
    if (!r) return
    const R = r.radius()
    const w = this.el.stage.clientWidth
    const h = this.el.stage.clientHeight
    let svg = ""
    for (const iss of (this.issues?.issues ?? []).slice(0, 12)) {
      const p = r.project(iss.lat, iss.lon)
      if (!p) continue
      const ring = Math.max(22, Math.min(220, (iss.radius_km / 6371) * R + 10))
      const on = iss.id === this.selected
      const color = OUTCOME_COLOR[iss.outcome]
      svg += `<circle class="pulse" cx="${p.x}" cy="${p.y}" r="${ring}" fill="none" stroke="${color}" stroke-width="${on ? 2.5 : 1.5}"/>`
      if (on) {
        const right = p.x < w * 0.62
        const lx = right ? p.x + ring + 24 : p.x - ring - 24 - 160
        const ly = Math.min(h - 50, Math.max(4, p.y + 18))
        const label = iss.label.length > 22 ? iss.label.slice(0, 21) + "…" : iss.label
        svg += `<line x1="${p.x}" y1="${p.y}" x2="${right ? lx : lx + 160}" y2="${ly + 20}" stroke="${color}"/>
<rect x="${lx}" y="${ly}" width="160" height="44" rx="8" fill="#1f0d12" stroke="${color}"/>
<text x="${lx + 10}" y="${ly + 18}" fill="var(--c-crit-2, #ff8a99)" font-size="11" font-family="var(--f-body, sans-serif)">${esc(label)} · ${fmt.format(iss.sims)} SIMs</text>
<text x="${lx + 10}" y="${ly + 34}" fill="var(--c-text, #e8f0fa)" font-size="11" font-family="var(--f-mono, monospace)">${pct(iss.rate)} fail · ×${iss.ratio.toFixed(1)}</text>`
      }
    }
    this.el.overlay.innerHTML = svg
  }

  private showMessage(text: string | null) {
    this.el.msg.hidden = !text
    this.el.msg.textContent = text ?? ""
  }

  // ---- side panels ----

  private renderAll() {
    this.renderCrumbs()
    this.renderStatus()
    this.renderTop()
    this.renderIssues()
    this.renderCell()
  }

  private renderCrumbs() {
    const sel = this.issues?.issues.find((i) => i.id === this.selected)
    this.el.crumbs.innerHTML =
      `<button data-action="world">World</button>` +
      (sel ? `<span>›</span><span>${esc(sel.label)}</span>` : "") +
      `<span>›</span><span>${this.level ? `Cells at level ${this.level}` : "Cells"}</span>` +
      `<span class="hint">zoom splits cells into smaller ones</span>`
  }

  private renderStatus() {
    const s = this.summary
    if (!s || !this.lastQuery) {
      this.el.status.innerHTML = ""
      return
    }
    const placed = total(s.totals) - total(s.unlocated)
    this.el.status.innerHTML = `<span class="faint">${fmt.format(this.cells.size)} cells · query ${this.lastQuery.ms.toFixed(0)} ms · ${fmt.format(placed)} of ${fmt.format(s.sims)} SIMs placed</span>`
  }

  private renderTop() {
    const s = this.summary
    let html = ""
    if (s?.simulated) {
      html += `<div class="band" role="status"><b>Simulated</b><span>Made-up SIMs and outcomes, kept apart from real campaigns.</span></div>`
    }
    if (this.error) html += `<div class="error">${esc(this.error)}</div>`
    if (s) {
      const t = s.totals
      const n = s.sims
      const done = t[O.done]
      const failed = FAILURES.reduce((a, f) => a + t[O[f]], 0)
      const df = n > 0 ? done / n : 0
      const ff = n > 0 ? failed / n : 0
      const C = 2 * Math.PI * 50
      const name = s.simulation?.name ?? s.campaign?.name ?? ""
      const rate = s.rate_per_sec > 0 ? `${fmt.format(Math.round(s.rate_per_sec))}/s` : "no results in the last minute"
      const eta = s.eta_seconds != null && s.eta_seconds > 0 ? ` · about ${duration(s.eta_seconds)} left` : ""
      html += `<div class="ring" style="margin-top:${s.simulated || this.error ? 14 : 0}px">
<svg viewBox="0 0 120 120" role="img" aria-label="${Math.round(df * 100)} percent done">
<circle cx="60" cy="60" r="50" fill="none" stroke="var(--c-track, #14203a)" stroke-width="10"/>
<circle cx="60" cy="60" r="50" fill="none" stroke="var(--c-ok, #34e0a1)" stroke-width="10" stroke-dasharray="${df * C} ${C}" transform="rotate(-90 60 60)"/>
<circle cx="60" cy="60" r="50" fill="none" stroke="var(--c-crit, #ff5c70)" stroke-width="10" stroke-dasharray="${ff * C} ${C}" stroke-dashoffset="${-df * C}" transform="rotate(-90 60 60)"/>
<text x="60" y="66" text-anchor="middle" fill="var(--c-text, #e8f0fa)" font-size="20" font-family="var(--f-display, sans-serif)">${Math.round(df * 100)}%</text>
</svg>
<div style="display:flex;flex-direction:column;gap:4px;min-width:0">
<span class="label">${esc(name)} · ${fmt.format(n)} SIMs</span>
<span class="big">${fmt.format(done)} done</span>
<span class="label">${rate}${eta}</span>
</div></div>
<div class="legend" style="margin-top:14px"><span class="label">Colour by outcome</span>`
      for (const o of LEGEND) {
        if (o === "skipped" && t[O.skipped] === 0) continue
        if (o === "other_failed" && t[O.other_failed] === 0) continue
        html += `<div class="row"><span><span style="color:${OUTCOME_COLOR[o]}">●</span> ${OUTCOME_LABEL[o]}</span><span class="num">${fmt.format(t[O[o]])}</span></div>`
      }
      html += `<div class="row dim"><span>○ ${OUTCOME_LABEL.not_started}</span><span class="num">${fmt.format(t[O.not_started])}</span></div>`
      const unplaced = total(s.unlocated)
      if (unplaced > 0) html += `<div class="row dim"><span>not on the map: no location yet</span><span class="num">${fmt.format(unplaced)}</span></div>`
      html += `</div>`
    }
    this.el.top.innerHTML = html
  }

  private renderIssues() {
    const s = this.summary
    const res = this.issues
    if (!s || !res) {
      this.el.issues.innerHTML = ""
      return
    }
    const list = res.issues
    let html = `<div class="issues${list.length ? "" : " calm"}"><span class="cap">${list.length ? "Local issues found" : "No local issues"}</span>`
    if (!list.length) {
      html += `<div class="label">${
        settled(s.totals) < 200
          ? "Too few results so far to compare areas."
          : "No area or region fails clearly more often than the rest of the campaign."
      }</div>`
    }
    for (const iss of list) html += this.issueHTML(iss)
    this.el.issues.innerHTML = html + `</div>`
  }

  private issueHTML(iss: Issue): string {
    const shared = iss.shared
      .filter((x) => x.share >= 0.5 && !(x.attribute === "region" && x.value === iss.label))
      .map((x) => `${SHARED_LABEL[x.attribute]} ${esc(x.value)} (${pct(x.share, 0)})`)
      .join(" · ")
    return `<button class="issue${iss.id === this.selected ? " on" : ""}" data-issue="${esc(iss.id)}">
<span class="t"><b>${esc(iss.label)}</b> · ${OUTCOME_LABEL[iss.outcome]} · ${pct(iss.rate)} against ${pct(iss.baseline)} elsewhere</span>
<span class="s">×${iss.ratio.toFixed(1)} · ${fmt.format(iss.failures)} of ${fmt.format(iss.sims)} SIMs${
      iss.kind === "area" ? ` · ${Math.round(iss.radius_km)} km across` : " · whole region"
    } · found ${ago(iss.first_seen)}</span>
${iss.shared.length ? `<span class="s">Shared by the failed SIMs: ${shared || "nothing in common"}</span>` : ""}
</button>`
  }

  private renderCell() {
    const c = this.cell
    if (!c) {
      this.el.cell.innerHTML = ""
      return
    }
    const n = total(c.counts)
    const set = settled(c.counts)
    let html = `<div class="card" aria-label="Cell details"><div class="head"><span class="cap" style="color:var(--c-accent, #46d9ff)">Cell ${c.lat.toFixed(2)} ${c.lon.toFixed(2)}</span><button class="btn" data-action="close-cell">Close</button></div>
<span class="label">${fmt.format(n)} SIMs · level ${c.level}${set > 0 ? ` · ${pct((set - c.counts[O.done]) / set)} of the finished ones failed` : ""}</span>
<select data-action="cell-outcome" aria-label="Show SIMs with outcome"><option value="">All outcomes</option>`
    for (const o of OUTCOMES) {
      if (c.counts[O[o]] > 0)
        html += `<option value="${o}"${o === this.cellOutcomeFilter ? " selected" : ""}>${OUTCOME_LABEL[o]} (${fmt.format(c.counts[O[o]])})</option>`
    }
    html += `</select>`
    const r = this.cellSIMs
    if (r) {
      const link = this.getAttribute("sim-link")
      html += `<div class="sims"><table><thead><tr><th>SIM</th><th>Outcome</th><th>Placed by</th></tr></thead><tbody>`
      for (const x of r.data) {
        const name = esc(x.iccid || x.id)
        const sim = link && this.source?.kind === "campaign" ? `<a href="${esc(link.replace("{id}", encodeURIComponent(x.id)))}">${name}</a>` : name
        const placed =
          x.located_by === "radio_cell" ? `radio cell ${esc(x.radio_cell)}` : x.located_by === "switch" ? `switch ${esc(x.switch)}` : "not placed"
        html += `<tr><td class="num">${sim}</td><td><span style="color:${OUTCOME_COLOR[x.outcome]}">●</span> ${OUTCOME_LABEL[x.outcome]}</td><td class="muted">${placed}${
          x.card_type ? `<div class="faint">${esc(x.card_type)}</div>` : ""
        }</td></tr>`
      }
      html += `</tbody></table></div>`
      if (r.total_pages > 1) {
        html += `<div class="pager"><button class="btn" data-action="prev"${this.cellPage <= 1 ? " disabled" : ""}>Previous</button>
<span class="faint">Page ${this.cellPage} of ${fmt.format(r.total_pages)} · ${fmt.format(r.total)} SIMs</span>
<button class="btn" data-action="next"${this.cellPage >= r.total_pages ? " disabled" : ""}>Next</button></div>`
      }
    } else {
      html += `<span class="faint">Loading</span>`
    }
    this.el.cell.innerHTML = html + `</div>`
  }

  private openCell(c: OpenCell) {
    this.cell = c
    this.cellOutcomeFilter = ""
    this.cellPage = 1
    this.cellSIMs = null
    this.renderCell()
    this.el.cell.scrollIntoView({ block: "nearest", behavior: "smooth" })
    this.loadCellSIMs()
    this.dispatchEvent(new CustomEvent("globe-cell", { detail: c, bubbles: true, composed: true }))
  }

  // ---- input ----

  private wire() {
    const st = this.el.stage
    st.addEventListener("pointerdown", (e) => {
      if ((e.target as Element).closest(".zoom")) return
      st.setPointerCapture(e.pointerId)
      this.drag = { x: e.clientX, y: e.clientY, lat: this.view.lat, lon: this.view.lon, moved: false }
    })
    st.addEventListener("pointermove", (e) => {
      const d = this.drag
      const r = this.renderer
      if (!d || !r) return
      const dx = e.clientX - d.x
      const dy = e.clientY - d.y
      if (!d.moved && Math.hypot(dx, dy) < 4) return
      if (!d.moved) st.classList.add("dragging")
      d.moved = true
      const degPerPx = 180 / Math.PI / r.radius()
      this.setView({ ...this.view, lat: d.lat + dy * degPerPx, lon: d.lon - dx * degPerPx })
    })
    const end = (e: PointerEvent, click: boolean) => {
      const d = this.drag
      this.drag = null
      st.classList.remove("dragging")
      const r = this.renderer
      if (!click || !d || d.moved || !r) return
      const rect = st.getBoundingClientRect()
      const hit = r.pick(e.clientX - rect.left, e.clientY - rect.top)
      const c = hit && this.cells.get(hit.token)
      if (hit && c) this.openCell({ token: hit.token, lat: c.lat, lon: c.lon, level: this.level, counts: c.counts })
    }
    st.addEventListener("pointerup", (e) => end(e, true))
    st.addEventListener("pointercancel", (e) => end(e, false))
    st.addEventListener(
      "wheel",
      (e) => {
        e.preventDefault()
        this.setView({ ...this.view, zoom: this.view.zoom * Math.exp(-e.deltaY * 0.0015) })
      },
      { passive: false }
    )
    st.addEventListener("keydown", (e) => {
      const step = 10 / this.view.zoom
      const v = this.view
      const keys: Record<string, View> = {
        ArrowLeft: { ...v, lon: v.lon - step },
        ArrowRight: { ...v, lon: v.lon + step },
        ArrowUp: { ...v, lat: v.lat + step },
        ArrowDown: { ...v, lat: v.lat - step },
        "+": { ...v, zoom: v.zoom * 1.5 },
        "=": { ...v, zoom: v.zoom * 1.5 },
        "-": { ...v, zoom: v.zoom / 1.5 },
      }
      if (keys[e.key]) {
        e.preventDefault()
        this.setView(keys[e.key])
      }
    })
    this.root.addEventListener("click", (e) => {
      const t = e.target as Element
      const zoom = t.closest<HTMLElement>("[data-zoom]")?.dataset.zoom
      if (zoom === "home") return this.setView({ ...this.view, zoom: 1 })
      if (zoom) return this.setView({ ...this.view, zoom: this.view.zoom * Number(zoom) })
      const issue = t.closest<HTMLElement>("[data-issue]")?.dataset.issue
      if (issue) return this.focusIssue(issue)
      const action = t.closest<HTMLElement>("[data-action]")?.dataset.action
      if (action === "world") return this.showWorld()
      if (action === "close-cell") {
        this.cell = null
        this.cellSIMs = null
        return this.renderCell()
      }
      if (action === "prev" || action === "next") {
        this.cellPage += action === "next" ? 1 : -1
        this.loadCellSIMs()
      }
    })
    this.root.addEventListener("change", (e) => {
      const t = e.target as HTMLSelectElement
      if (t.dataset.action === "cell-outcome") {
        this.cellOutcomeFilter = t.value as Outcome | ""
        this.cellPage = 1
        this.loadCellSIMs()
      }
    })
  }
}

if (!customElements.get("idnteq-campaign-globe")) customElements.define("idnteq-campaign-globe", CampaignGlobe)
