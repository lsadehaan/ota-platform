import type { Algo, CampaignCardStatus, CampaignStatus, PoR, Role } from "./types"

// ---- Roles

export const ROLES: Role[] = ["viewer", "operator", "key_custodian", "admin"]

export const ROLE_LABEL: Record<Role, string> = {
  viewer: "Viewer",
  operator: "Operator",
  key_custodian: "Key custodian",
  admin: "Admin",
}

export const ROLE_HELP: Record<Role, string> = {
  viewer: "Sees campaigns, cards and results; changes nothing",
  operator: "Runs campaigns; edits cards, groups, scripts and CAP files without keys",
  key_custodian: "Loads and changes card keys; sees key imports",
  admin: "Everything, including profiles, users, API keys and the audit trail",
}

// ---- Status labels

export const CAMPAIGN_STATUS_LABEL: Record<CampaignStatus, string> = {
  draft: "Draft",
  scheduled: "Scheduled",
  running: "Running",
  paused: "Paused",
  completed: "Completed",
  completed_with_errors: "Completed with errors",
  failed: "Failed",
  aborted: "Aborted",
}

export const CARD_STATUS_LABEL: Record<CampaignCardStatus, string> = {
  pending: "Pending",
  queued: "Queued — waiting for another campaign on this card",
  awaiting_dlr: "Waiting for delivery",
  awaiting_por: "Waiting for PoR",
  awaiting_session: "Waiting for the card to connect (SCP81)",
  in_session: "Admin session running (SCP81)",
  completed: "Done",
  failed: "Failed",
  unknown: "Unknown: the command may have run on the card",
  skipped: "Skipped",
}

export type Tone = "neutral" | "info" | "success" | "warning" | "danger"

export const TONE_CLASS: Record<Tone, string> = {
  neutral: "bg-muted text-muted-foreground border-transparent",
  info: "bg-blue-100 text-blue-800 border-transparent",
  success: "bg-green-100 text-green-800 border-transparent",
  warning: "bg-amber-100 text-amber-800 border-transparent",
  danger: "bg-red-100 text-red-800 border-transparent",
}

export function campaignTone(s: string): Tone {
  switch (s) {
    case "running":
      return "info"
    case "completed":
      return "success"
    case "completed_with_errors":
    case "paused":
    case "scheduled":
      return "warning"
    case "failed":
    case "aborted":
      return "danger"
    default:
      return "neutral"
  }
}

export function cardTone(s: string): Tone {
  switch (s) {
    case "awaiting_dlr":
    case "awaiting_por":
    case "awaiting_session":
    case "in_session":
      return "info"
    case "queued":
    case "unknown":
      return "warning"
    case "completed":
      return "success"
    case "failed":
      return "danger"
    default:
      return "neutral"
  }
}

export function isCampaignActive(s: string): boolean {
  return s === "running" || s === "scheduled"
}

// ---- Times

export function formatDateTime(iso: string | null | undefined): string {
  if (!iso) return "—"
  const d = new Date(iso)
  if (isNaN(d.getTime())) return "—"
  return d.toLocaleString(undefined, {
    year: "numeric",
    month: "short",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
    hour12: false,
  })
}

export function formatClock(d: Date | string): string {
  const date = typeof d === "string" ? new Date(d) : d
  return date.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false })
}

// ---- Hex

/** Lowercase, without spaces or line breaks. */
export function normalizeHex(s: string): string {
  return s.replace(/\s+/g, "").toLowerCase()
}

/** null when valid, else a message. */
export function hexProblem(raw: string, opts: { maxBytes?: number; exactBytes?: number[]; label?: string } = {}): string | null {
  const label = opts.label ?? "Value"
  const h = normalizeHex(raw)
  if (!h) return `${label} is empty.`
  if (!/^[0-9a-f]*$/.test(h)) return `${label} may only contain 0–9 and a–f.`
  if (h.length % 2 !== 0) return `${label} has an odd number of hex digits; each byte is two digits.`
  const bytes = h.length / 2
  if (opts.exactBytes && !opts.exactBytes.includes(bytes)) {
    return `${label} must be ${opts.exactBytes.join(" or ")} bytes (${opts.exactBytes.map((b) => b * 2).join(" or ")} hex digits); it has ${bytes}.`
  }
  if (opts.maxBytes && bytes > opts.maxBytes) return `${label} is ${bytes} bytes; the limit is ${opts.maxBytes}.`
  return null
}

/** Groups hex into bytes for reading. */
export function spacedHex(hex: string): string {
  return normalizeHex(hex).replace(/(..)(?=.)/g, "$1 ")
}

// ---- Card numbers and keys

export function iccidProblem(v: string): string | null {
  if (!v) return "Enter the ICCID."
  if (!/^\d+$/.test(v)) return "The ICCID has digits only."
  if (v.length < 18 || v.length > 20) return `The ICCID has 18 to 20 digits; this has ${v.length}.`
  return null
}

export function imsiProblem(v: string): string | null {
  if (!v) return "Enter the IMSI."
  if (!/^\d+$/.test(v)) return "The IMSI has digits only."
  if (v.length !== 15) return `The IMSI has 15 digits; this has ${v.length}.`
  return null
}

export function msisdnProblem(v: string): string | null {
  if (!v) return "Enter the MSISDN (the card's phone number)."
  if (!/^\d+$/.test(v)) return "The MSISDN has digits only, without + or spaces."
  if (v.length > 15) return "The MSISDN has at most 15 digits."
  return null
}

export function keyLengths(algo: Algo | undefined): number[] {
  return algo === "AES" ? [16, 32] : [8, 16, 24]
}

// ---- PLMN

export function plmnProblem(v: string): string | null {
  if (!/^\d{5,6}$/.test(v)) return "A network is MCC (3 digits) + MNC (2 or 3 digits), e.g. 00101."
  return null
}

export function formatPlmn(v: string): string {
  return v.length >= 5 ? `${v.slice(0, 3)}-${v.slice(3)}` : v
}

// ---- PoR

export const TRANSPORT_LABEL: Record<string, string> = {
  deliver_report: "Delivery report",
  mo_sms: "Separate SMS",
}

export function swText(sw: string | undefined | null): string {
  if (!sw) return "—"
  const s = sw.toLowerCase()
  if (s === "9000") return "9000 (OK)"
  if (s.startsWith("91")) return `${s} (OK, proactive command pending)`
  if (s === "6a82") return "6a82 (file not found)"
  if (s === "6982") return "6982 (security status not satisfied)"
  if (s === "6b00") return "6b00 (wrong offset)"
  if (s === "6700") return "6700 (wrong length)"
  if (s.startsWith("6c")) return `${s} (wrong length, expected ${parseInt(s.slice(2), 16)})`
  return s
}

export function porSummary(por: PoR | null | undefined): string {
  if (!por) return "—"
  return por.status_text || (por.ok ? "OK" : `Status ${por.status_code}`)
}
