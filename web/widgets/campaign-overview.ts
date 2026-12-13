// <idnteq-ota-campaign-overview>: one campaign at a glance for dashboards:
// the progress ring with one arc per outcome, the outcomes with their counts,
// the rate and the local issues found. The same numbers as the globe beside it.
//
//   <idnteq-ota-campaign-overview></idnteq-ota-campaign-overview>
//   <idnteq-ota-campaign-overview campaign="UUID"></idnteq-ota-campaign-overview>
//
// Attributes
//   campaign, simulation  what to show; without either, the newest running
//                         campaign (else the newest started one)
//   base                  the engine's base URL ("/" standalone, "/p/<id>/"
//                         behind the console); default: the folder above
//                         widgets.js
//   instance              the engine's instance id, passed on in events
//   campaign-link         link of the campaign's name, {id} replaced by its id;
//                         default <base>campaigns/view/?id={id}
// Properties
//   authorization         Authorization header value (absent: the site's cookies)
// Events (bubble, composed)
//   idnteq-select         detail {kind: "campaign", id, instance, label} when
//                         the name is chosen; preventDefault() keeps the link
//                         from opening

import { ApiFailure, GlobeClient, type GlobeSource } from "./client"
import { apiBase, esc, legendHTML, productBase, ringHTML, SIMULATED_BAND, SUMMARY_CSS, takeEarlyProperty } from "./common"
import { fmt, pct, type GlobeSummary, type IssuesResult, OUTCOME_LABEL } from "./model"

const POLL = 3000
const POLL_ISSUES = 10000
const FOLLOW = 30000

const CSS = `
:host { display: block; color: var(--c-text, #e8f0fa); font-family: var(--f-body, "IBM Plex Sans", system-ui, sans-serif); font-size: var(--fs-body, 13px); }
* { box-sizing: border-box; }
a { color: var(--c-text, #e8f0fa); text-decoration: none; }
a:hover { color: var(--c-accent-2, #9bebff); }
:focus-visible { outline: none; box-shadow: var(--focus-ring, 0 0 0 2px #060a12, 0 0 0 4px #46d9ff); border-radius: 4px; }
.num { font-family: var(--f-mono, "JetBrains Mono", monospace); font-variant-numeric: tabular-nums; }
.label { font-size: var(--fs-small, 12px); color: var(--c-text-2, #93a7c2); }
.wrap { display: flex; flex-direction: column; gap: 14px; }
.head { display: flex; align-items: baseline; justify-content: space-between; gap: var(--s-3, 12px); }
.name { font-family: var(--f-display, "Sora", system-ui, sans-serif); font-size: var(--fs-lede, 15px); min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.chip { flex: none; font-family: var(--f-mono, monospace); font-size: var(--fs-tiny, 11px); letter-spacing: var(--ls-label, 0.12em); text-transform: uppercase; border: 1px solid currentColor; border-radius: var(--r-pill, 999px); padding: 2px 8px; color: var(--c-text-3, #5f7799); }
.chip.run { color: var(--c-accent, #46d9ff); }
.chip.ok { color: var(--c-ok, #34e0a1); }
.chip.warn { color: var(--c-warn, #ffb547); }
.chip.crit { color: var(--c-crit, #ff5c70); }
.issues { font-size: var(--fs-small, 12px); color: var(--c-text-2, #93a7c2); border-top: 1px solid var(--c-line, #1a2740); padding-top: 10px; }
.issues.found { color: var(--c-crit-2, #ff8a99); }
.error { color: var(--c-crit-2, #ff8a99); font-size: var(--fs-small, 12px); }
.empty { color: var(--c-text-2, #93a7c2); padding: var(--s-4, 16px) 0; }
${SUMMARY_CSS}`

const TONE: Record<string, string> = {
  running: "run",
  generating: "run",
  completed: "ok",
  scheduled: "warn",
  paused: "warn",
  completed_with_errors: "warn",
  failed: "crit",
  aborted: "crit",
}

export class CampaignOverview extends HTMLElement {
  static observedAttributes = ["campaign", "simulation", "base", "campaign-link"]

  private root: ShadowRoot
  private auth: string | null = null
  private client: GlobeClient | null = null
  private source: GlobeSource | null = null
  private follows = false
  private summary: GlobeSummary | null = null
  private issues: IssuesResult | null = null
  private error: string | null = null
  private empty: string | null = null
  private timers: number[] = []
  private generation = 0
  private restartFrame = 0

  constructor() {
    super()
    this.root = this.attachShadow({ mode: "open" })
    this.root.innerHTML = `<style>${CSS}</style><div class="wrap" aria-live="polite"></div>`
    this.root.addEventListener("click", (e) => this.onClick(e as MouseEvent))
  }

  get authorization(): string | null {
    return this.auth
  }
  set authorization(v: string | null) {
    this.auth = v
    if (this.isConnected) this.scheduleRestart()
  }

  connectedCallback() {
    const early = takeEarlyProperty<string | null>(this, "authorization")
    if (early !== undefined) this.auth = early
    this.scheduleRestart()
  }

  disconnectedCallback() {
    cancelAnimationFrame(this.restartFrame)
    this.stop()
  }

  attributeChangedCallback() {
    if (this.isConnected) this.scheduleRestart()
  }

  private scheduleRestart() {
    cancelAnimationFrame(this.restartFrame)
    this.restartFrame = requestAnimationFrame(() => this.restart())
  }

  private stop() {
    this.timers.forEach((t) => clearInterval(t))
    this.timers = []
    this.generation++
  }

  private restart() {
    this.stop()
    const gen = this.generation
    const campaign = this.getAttribute("campaign")
    const simulation = this.getAttribute("simulation")
    this.source = campaign ? { kind: "campaign", id: campaign } : simulation ? { kind: "simulation", id: simulation } : null
    this.follows = !this.source
    this.client = new GlobeClient(apiBase(this), () => this.auth)
    this.summary = null
    this.issues = null
    this.error = null
    this.empty = null
    this.render()
    const every = (ms: number, fn: () => void) => {
      fn()
      this.timers.push(window.setInterval(() => gen === this.generation && fn(), ms))
    }
    if (this.follows) every(FOLLOW, () => this.pick(gen))
    every(POLL, () => this.loadSummary(gen))
    every(POLL_ISSUES, () => this.loadIssues(gen))
  }

  private async pick(gen: number) {
    try {
      const c = await this.client?.latestCampaign()
      if (gen !== this.generation) return
      if (!c) {
        this.source = null
        this.empty = "No campaign yet."
      } else if (this.source?.id !== c.id) {
        this.source = { kind: "campaign", id: c.id }
        this.summary = null
        this.issues = null
        this.empty = null
        this.loadSummary(gen)
        this.loadIssues(gen)
      }
      this.render()
    } catch (e) {
      if (gen === this.generation) this.fail(e)
    }
  }

  private fail(e: unknown) {
    this.error = e instanceof ApiFailure && e.status === 401 ? "Sign in to see campaigns." : e instanceof Error ? e.message : String(e)
    this.render()
  }

  private async loadSummary(gen: number) {
    if (!this.client || !this.source) return
    try {
      const s = await this.client.summary(this.source)
      if (gen !== this.generation) return
      this.summary = s
      this.error = null
      this.render()
    } catch (e) {
      if (gen === this.generation) this.fail(e)
    }
  }

  private async loadIssues(gen: number) {
    if (!this.client || !this.source) return
    try {
      const r = await this.client.issues(this.source)
      if (gen !== this.generation) return
      this.issues = r
      this.render()
    } catch {
      // the summary shows the error
    }
  }

  private link(id: string): string {
    const tpl = this.getAttribute("campaign-link")
    if (tpl) return tpl.replace("{id}", encodeURIComponent(id))
    return new URL(`campaigns/view/?id=${encodeURIComponent(id)}`, productBase(this)).href
  }

  private onClick(e: MouseEvent) {
    const a = (e.target as Element).closest("a[data-id]") as HTMLAnchorElement | null
    if (!a) return
    const ev = new CustomEvent("idnteq-select", {
      detail: { kind: "campaign", id: a.dataset.id, instance: this.getAttribute("instance") ?? undefined, label: a.textContent ?? "" },
      bubbles: true,
      composed: true,
      cancelable: true,
    })
    if (!this.dispatchEvent(ev)) e.preventDefault()
  }

  private render() {
    const wrap = this.root.querySelector(".wrap")!
    const s = this.summary
    let html = ""
    if (this.error) html += `<div class="error">${esc(this.error)}</div>`
    if (!s) {
      html += `<div class="empty">${esc(this.empty ?? (this.error ? "" : "Loading"))}</div>`
      wrap.innerHTML = html
      return
    }
    const name = s.simulation?.name ?? s.campaign?.name ?? ""
    const status = s.simulation?.status ?? s.campaign?.status ?? ""
    const nameHTML =
      s.campaign && this.source?.kind === "campaign"
        ? `<a class="name" href="${esc(this.link(s.campaign.id))}" data-id="${esc(s.campaign.id)}" title="${esc(name)}">${esc(name)}</a>`
        : `<span class="name" title="${esc(name)}">${esc(name)}</span>`
    html += `<div class="head">${nameHTML}<span class="chip ${TONE[status] ?? ""}">${esc(status.replace(/_/g, " "))}</span></div>`
    if (s.simulated) html += SIMULATED_BAND
    html += ringHTML(s, "") + legendHTML(s, "")
    const list = this.issues?.issues ?? []
    if (this.issues) {
      if (list.length) {
        const w = list[0]
        html += `<div class="issues found" role="status">${fmt.format(list.length)} local issue${list.length === 1 ? "" : "s"} · worst ${esc(w.label)}: ${
          OUTCOME_LABEL[w.outcome]
        } ${pct(w.rate)} against ${pct(w.baseline)} elsewhere</div>`
      } else {
        html += `<div class="issues">No local issues</div>`
      }
    }
    wrap.innerHTML = html
  }
}

if (!customElements.get("idnteq-ota-campaign-overview")) customElements.define("idnteq-ota-campaign-overview", CampaignOverview)
