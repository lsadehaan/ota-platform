// Shared by the OTA widgets (integration contract, section 3): where the
// engine is, HTML escaping, the Authorization property and the summary view
// (progress ring and outcomes) that the globe and the overview both show.

import { ApiFailure } from "./client"
import { duration, fmt, FAILURES, O, OUTCOME_COLOR, OUTCOME_LABEL, total, type GlobeSummary, type Outcome } from "./model"

export const esc = (s: unknown) =>
  String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]!)

/**
 * The engine's base URL: the `base` attribute ("/" standalone, "/p/<instance>/"
 * behind the console), else the folder above widgets.js, so the element works
 * behind a proxy under any path.
 */
export function productBase(el: Element): URL {
  const b = el.getAttribute("base")
  if (b) return new URL(b.endsWith("/") ? b : b + "/", document.baseURI)
  return new URL("../", import.meta.url)
}

/** API v1 of the engine. */
export function apiBase(el: Element): URL {
  return new URL("api/v1/", productBase(el))
}

/** A property set before the element was defined sits on the instance and hides the setter. */
export function takeEarlyProperty<T>(el: object, name: string): T | undefined {
  if (!Object.prototype.hasOwnProperty.call(el, name)) return undefined
  const v = (el as any)[name] as T
  delete (el as any)[name]
  return v
}

/** Outcomes in the ring and the list, in this order; "not started" is the ring's track. */
export const LEGEND: Outcome[] = ["done", "waiting", "not_delivered", "refused", "no_reply", "other_failed", "skipped"]

export const SUMMARY_CSS = `
.ring { display: flex; gap: 14px; align-items: center; }
.ring svg { width: 100px; height: 100px; flex: none; }
.big { font-family: var(--f-display, "Sora", system-ui, sans-serif); font-size: var(--fs-stat, 24px); }
.legend { display: flex; flex-direction: column; gap: 7px; }
.row { display: flex; justify-content: space-between; gap: var(--s-3, 12px); }
.row.dim { color: var(--c-text-3, #5f7799); }
.label.bad { color: var(--c-crit-2, #ff8a99); }
.band { display: flex; gap: var(--s-3, 12px); align-items: baseline; border: 1px solid var(--c-warn, #ffb547); background: var(--c-warn-bg, #2a1e08); color: var(--c-warn, #ffb547); border-radius: var(--r-tile, 10px); padding: var(--s-2, 8px) var(--s-3, 12px); font-size: var(--fs-small, 12px); }
.band b { font-family: var(--f-mono, monospace); letter-spacing: var(--ls-label, 0.12em); text-transform: uppercase; }
.ring circle.seg { transition: stroke-dasharray var(--t-fast, 120ms), stroke-dashoffset var(--t-fast, 120ms); }
@media (prefers-reduced-motion: reduce) { .ring circle.seg { transition: none; } }
`

/** Statuses of a campaign or simulation that has finished, with the word the ring shows. */
const FINISHED: Record<string, string> = {
  completed: "Finished",
  completed_with_errors: "Finished",
  failed: "Finished",
  aborted: "Stopped",
}

/** The progress ring: one arc per outcome over the track of SIMs not started. */
export function ringHTML(s: GlobeSummary, name: string): string {
  const t = s.totals
  const n = s.sims
  const C = 2 * Math.PI * 50
  let at = 0
  let arcs = ""
  for (const o of LEGEND) {
    const f = n > 0 ? t[O[o]] / n : 0
    if (f <= 0) continue
    arcs += `<circle class="seg" cx="60" cy="60" r="50" fill="none" stroke="${OUTCOME_COLOR[o]}" stroke-width="10" stroke-dasharray="${f * C} ${C}" stroke-dashoffset="${-at * C}" transform="rotate(-90 60 60)"/>`
    at += f
  }
  const done = t[O.done]
  const df = n > 0 ? done / n : 0
  const failed = FAILURES.reduce((a, f) => a + t[O[f]], 0)
  const end = FINISHED[s.simulation?.status ?? s.campaign?.status ?? ""]
  const centre = end
    ? `<text x="60" y="65" text-anchor="middle" fill="var(--c-text, #e8f0fa)" font-size="15" font-family="var(--f-display, sans-serif)">${end}</text>`
    : `<text x="60" y="66" text-anchor="middle" fill="var(--c-text, #e8f0fa)" font-size="20" font-family="var(--f-display, sans-serif)">${Math.round(df * 100)}%</text>`
  const aria = end
    ? `${end}: ${fmt.format(done)} succeeded, ${fmt.format(failed)} failed`
    : `${Math.round(df * 100)} percent done, ${fmt.format(failed)} failed`
  let side: string
  if (end) {
    side = `<span class="big">${fmt.format(done)} succeeded</span>
<span class="label${failed > 0 ? " bad" : ""}">${fmt.format(failed)} failed</span>`
  } else {
    const rate = s.rate_per_sec > 0 ? `${fmt.format(Math.round(s.rate_per_sec))}/s` : "no results in the last minute"
    const eta = s.eta_seconds != null && s.eta_seconds > 0 ? ` · about ${duration(s.eta_seconds)} left` : ""
    side = `<span class="big">${fmt.format(done)} done</span>
<span class="label">${rate}${eta}</span>`
  }
  return `<div class="ring">
<svg viewBox="0 0 120 120" role="img" aria-label="${aria}">
<circle cx="60" cy="60" r="50" fill="none" stroke="var(--c-track, #14203a)" stroke-width="10"/>${arcs}
${centre}
</svg>
<div style="display:flex;flex-direction:column;gap:4px;min-width:0">
<span class="label">${name ? `${esc(name)} · ` : ""}${fmt.format(n)} SIMs</span>
${side}
</div></div>`
}

/** The outcomes with their counts. */
export function legendHTML(s: GlobeSummary, title = "Colour by outcome"): string {
  const t = s.totals
  let html = `<div class="legend">${title ? `<span class="label">${esc(title)}</span>` : ""}`
  for (const o of LEGEND) {
    if ((o === "skipped" || o === "other_failed") && t[O[o]] === 0) continue
    html += `<div class="row"><span><span style="color:${OUTCOME_COLOR[o]}" aria-hidden="true">●</span> ${OUTCOME_LABEL[o]}</span><span class="num">${fmt.format(t[O[o]])}</span></div>`
  }
  html += `<div class="row dim"><span><span aria-hidden="true">○</span> ${OUTCOME_LABEL.not_started}</span><span class="num">${fmt.format(t[O.not_started])}</span></div>`
  const unplaced = total(s.unlocated)
  if (unplaced > 0) html += `<div class="row dim"><span>not on the map: no location yet</span><span class="num">${fmt.format(unplaced)}</span></div>`
  return html + `</div>`
}

export const SIMULATED_BAND = `<div class="band" role="status"><b>Simulated</b><span>Made-up SIMs and outcomes, kept apart from real campaigns.</span></div>`

/**
 * The campaign globe is optional (the engine's settings): while it is off the
 * engine answers its requests with 409 and campaign_globe "off". Returns
 * whether the caller may turn it on, or null for any other failure.
 */
export function globeOff(e: unknown): { canTurnOn: boolean } | null {
  if (e instanceof ApiFailure && e.status === 409 && e.body?.campaign_globe === "off") return { canTurnOn: e.body.can_turn_on === true }
  return null
}

/** The off state: a plain line, and for an admin the way to the settings (`settings-link`, default <base>settings/). */
export function globeOffHTML(el: Element, canTurnOn: boolean): string {
  const link = el.getAttribute("settings-link") || new URL("settings/", productBase(el)).href
  return `<div class="off" role="status"><div>The campaign globe is off.</div>${
    canTurnOn ? `<a href="${esc(link)}">Turn it on in Settings</a>` : ""
  }</div>`
}

export const OFF_CSS = `
.off { display: flex; flex-direction: column; gap: 6px; align-items: center; color: var(--c-text-2, #93a7c2); }
.off a { pointer-events: auto; color: var(--c-accent-2, #9bebff); }
`
