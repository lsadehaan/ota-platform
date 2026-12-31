// Client for the OTA Platform REST API v1. The console is served by the engine on the
// same origin; behind the IDNTEQ console's proxy under a path prefix (BASE). The browser
// sends the session cookie, or the proxy adds the console user; no key is kept here.

import type {
  ScriptVersion,
  CardGroupRule,
  KeyFileImport,
  KeyImportBatch,
  SMSCLink,
  ActivityEntry,
  ApiKey,
  Application,
  ApplicationFields,
  AuditEvent,
  Campaign,
  CampaignCard,
  CAPFile,
  CAPPreview,
  Card,
  CardCounters,
  CreateKeyRotationBody,
  EngineSettings,
  SendWindow,
  CardKeyInfo,
  CardSCP81,
  CardGroup,
  CardImportResult,
  CreateCampaignBody,
  CreatedApiKey,
  DashboardKPIs,
  EFInfo,
  ErrorSummary,
  Health,
  KeystoreStatus,
  Me,
  Message,
  Page,
  Preset,
  Profile,
  ProfileFields,
  Role,
  SCP81Session,
  SCP81Status,
  Script,
  Template,
  TemplateBuild,
  ThroughputPoint,
  User,
} from "./types"
import { BASE } from "./base"

type UnauthorizedHandler = () => void
let unauthorizedHandler: UnauthorizedHandler | null = null

/** Called when the session ends (401); the auth provider returns to sign-in. */
export function setUnauthorizedHandler(fn: UnauthorizedHandler | null) {
  unauthorizedHandler = fn
}

export class ApiError extends Error {
  status: number
  /** The rest of the error body (e.g. details of a rejected import). */
  body: Record<string, unknown>
  constructor(status: number, message: string, body: Record<string, unknown> = {}) {
    super(message)
    this.status = status
    this.body = body
  }
}

/** A message for a person, from any thrown value. */
export function errorText(err: unknown): string {
  if (err instanceof ApiError) return err.message
  if (err instanceof Error) return err.message
  return String(err)
}

type Params = Record<string, string | number | undefined | null>

interface RequestOptions {
  method?: string
  body?: unknown
  params?: Params
  /** a 401 is the answer, not an ended session (sign-in, setup) */
  quiet401?: boolean
}

export function buildURL(path: string, params?: Params): string {
  const url = new URL(BASE + path, window.location.origin)
  if (params) {
    for (const [k, v] of Object.entries(params)) {
      if (v !== undefined && v !== null && v !== "") url.searchParams.set(k, String(v))
    }
  }
  return url.pathname + url.search
}

async function send(path: string, opts: RequestOptions = {}): Promise<Response> {
  // X-Requested-With: the engine refuses cookie requests that change something without it.
  const headers: Record<string, string> = { Accept: "application/json", "X-Requested-With": "ota-console" }
  let body: BodyInit | undefined
  if (opts.body instanceof FormData) {
    body = opts.body
  } else if (opts.body !== undefined) {
    headers["Content-Type"] = "application/json"
    body = JSON.stringify(opts.body)
  }
  let res: Response
  try {
    res = await fetch(buildURL(path, opts.params), { method: opts.method ?? "GET", headers, body, credentials: "same-origin" })
  } catch {
    throw new ApiError(0, "The engine could not be reached. Check the network connection.")
  }
  if (!res.ok) {
    let message = res.statusText || `Request failed (${res.status})`
    let body: Record<string, unknown> = {}
    try {
      const json = await res.json()
      if (json && typeof json === "object") body = json
      if (json && typeof json.error === "string" && json.error) message = json.error
    } catch {
      // body was not JSON
    }
    if (res.status === 401 && !opts.quiet401) {
      unauthorizedHandler?.()
    }
    throw new ApiError(res.status, message, body)
  }
  return res
}

async function readJSON(res: Response): Promise<any> {
  if (res.status === 204) return null
  const text = await res.text()
  if (!text) return null
  return JSON.parse(text)
}

/** Single resource: unwraps {data: ...}. */
async function one<T>(path: string, opts: RequestOptions = {}): Promise<T> {
  const json = await readJSON(await send(path, opts))
  return (json?.data ?? null) as T
}

/** List: keeps the envelope with total/page/page_size/total_pages. */
async function list<T>(path: string, params?: Params): Promise<Page<T>> {
  const json = await readJSON(await send(path, { params }))
  return {
    data: json?.data ?? [],
    total: json?.total ?? json?.data?.length ?? 0,
    page: json?.page ?? 1,
    page_size: json?.page_size ?? json?.data?.length ?? 0,
    total_pages: json?.total_pages ?? 1,
  }
}

/** Plain array under data (lists the contract does not paginate). */
async function many<T>(path: string, params?: Params): Promise<T[]> {
  const json = await readJSON(await send(path, { params }))
  return (json?.data ?? []) as T[]
}

const post = <T>(path: string, body?: unknown) => one<T>(path, { method: "POST", body: body ?? {} })
const put = <T>(path: string, body: unknown) => one<T>(path, { method: "PUT", body })
const del = <T = unknown>(path: string, body?: unknown) => one<T>(path, { method: "DELETE", body })

/** Fetches a file and saves it in the browser. */
export async function download(path: string, filename: string, params?: Params) {
  const res = await send(path, { params })
  const blob = await res.blob()
  const url = URL.createObjectURL(blob)
  const a = document.createElement("a")
  a.href = url
  a.download = filename
  document.body.appendChild(a)
  a.click()
  a.remove()
  URL.revokeObjectURL(url)
}

const V1 = "/api/v1"

export const authAPI = {
  me: () => one<Me>(`${V1}/me`, { quiet401: true }),
  status: () => one<{ users: boolean }>(`${V1}/auth/status`),
  signIn: (username: string, password: string) =>
    one<Me>(`${V1}/auth/sign-in`, { method: "POST", body: { username, password }, quiet401: true }),
  setup: (body: { api_key: string; username: string; display_name: string; password: string }) =>
    one<Me>(`${V1}/auth/setup`, { method: "POST", body, quiet401: true }),
  signOut: () => one<null>(`${V1}/auth/sign-out`, { method: "POST", body: {} }),
  changePassword: (current_password: string, new_password: string) =>
    post<Me>(`${V1}/me/password`, { current_password, new_password }),
}

export const keysAPI = {
  list: () => list<ApiKey>(`${V1}/keys`, { page_size: 100 }),
  create: (body: { name: string; role: Role }) => post<CreatedApiKey>(`${V1}/keys`, body),
  revoke: (id: string) => del<ApiKey>(`${V1}/keys/${id}`),
}

export const usersAPI = {
  list: () => many<User>(`${V1}/users`),
  create: (body: { username: string; display_name: string; role: Role; password: string }) => post<User>(`${V1}/users`, body),
  update: (id: string, body: { display_name?: string; role?: Role; disabled?: boolean; password?: string }) =>
    put<User>(`${V1}/users/${id}`, body),
}

export const auditAPI = {
  list: (params?: Params) => list<AuditEvent>(`${V1}/audit`, params),
  export: (params?: Params) => download(`${V1}/audit/export`, "audit.csv", params),
}

export const keystoreAPI = {
  status: () => one<KeystoreStatus>(`${V1}/keystore`),
}

export const keyImportsAPI = {
  list: (params?: Params) => list<KeyImportBatch>(`${V1}/key-imports`, params),
  uploadFile: (body: { file: File; mode: "insert-only" | "upsert"; dryRun: boolean; algorithm?: string; transportKey?: string }) => {
    const form = new FormData()
    form.append("file", body.file)
    form.append("mode", body.mode)
    form.append("dry_run", body.dryRun ? "true" : "false")
    if (body.algorithm) form.append("algorithm", body.algorithm)
    if (body.transportKey) form.append("transport_key", body.transportKey)
    return one<KeyFileImport>(`${V1}/key-imports/file`, { method: "POST", body: form })
  },
}

export const smscAPI = {
  link: () => one<SMSCLink>(`${V1}/smsc/link`),
  setSending: (sending: boolean, reason: string) => put<SMSCLink>(`${V1}/smsc/link`, { sending, reason }),
  setRateCap: (perSec: number | null) => put<SMSCLink>(`${V1}/smsc/rate-cap`, { rate_cap_sms_per_sec: perSec }),
}

export const settingsAPI = {
  get: () => one<EngineSettings>(`${V1}/settings`),
  update: (body: Partial<Pick<EngineSettings, "start_approval" | "default_send_window" | "message_retention_days" | "card_state_retention_days" | "campaign_globe">> & { delete_card_results?: boolean }) =>
    put<EngineSettings>(`${V1}/settings`, body),
}

export const keyRotationsAPI = {
  list: () => list<Campaign>(`${V1}/campaigns`, { type: "key_rotation", page_size: 50 }),
  create: (body: CreateKeyRotationBody) => post<Campaign>(`${V1}/key-rotations`, body),
}

export const profilesAPI = {
  list: (params?: Params) => list<Profile>(`${V1}/profiles`, { page_size: 100, ...params }),
  get: (id: string) => one<Profile>(`${V1}/profiles/${id}`),
  create: (body: ProfileFields & { applications?: ApplicationFields[] }) => post<Profile>(`${V1}/profiles`, body),
  update: (id: string, body: Partial<ProfileFields>) => put<Profile>(`${V1}/profiles/${id}`, body),
  delete: (id: string) => del(`${V1}/profiles/${id}`),
  createApplication: (profileId: string, body: ApplicationFields) =>
    post<Application>(`${V1}/profiles/${profileId}/applications`, body),
  updateApplication: (profileId: string, appId: string, body: Partial<ApplicationFields>) =>
    put<Application>(`${V1}/profiles/${profileId}/applications/${appId}`, body),
  deleteApplication: (profileId: string, appId: string) => del(`${V1}/profiles/${profileId}/applications/${appId}`),
  presets: () => many<Preset>(`${V1}/presets`),
}

export interface CardWrite {
  iccid?: string
  imsi?: string
  msisdn?: string
  profile_id?: string
  /** The card's SCP80 key set, 1 to 15. */
  kvn?: number
  kic?: string
  kid?: string
  kek?: string
  status?: string
}

export const cardsAPI = {
  list: (params?: Params) => list<Card>(`${V1}/cards`, params),
  get: (id: string) => one<Card>(`${V1}/cards/${id}`),
  create: (body: CardWrite) => post<Card>(`${V1}/cards`, body),
  update: (id: string, body: CardWrite) => put<Card>(`${V1}/cards/${id}`, body),
  delete: (id: string) => del(`${V1}/cards/${id}`),
  counters: async (id: string): Promise<CardCounters> => {
    const json = await readJSON(await send(`${V1}/cards/${id}/counters`))
    return { data: json?.data ?? [], time_floor: json?.time_floor === true, busy: json?.busy ?? "" }
  },
  resyncCounter: (id: string, appId: string, counter: string) =>
    one<unknown>(`${V1}/cards/${id}/counters/${appId}`, { method: "PUT", body: { counter } }),
  keys: (id: string) => many<CardKeyInfo>(`${V1}/cards/${id}/keys`),
  /** Starts a key check campaign for the card. */
  checkKeys: (id: string) => post<Campaign>(`${V1}/cards/${id}/check-keys`),
  scp81: (id: string) => one<CardSCP81>(`${V1}/cards/${id}/scp81`),
  messages: (id: string, params?: Params) => list<Message>(`${V1}/cards/${id}/messages`, params),
  /** Registers the cards of a file; a dry run only checks it. */
  import: (file: File, dryRun: boolean) => {
    const form = new FormData()
    form.append("file", file)
    form.append("dry_run", String(dryRun))
    return one<CardImportResult>(`${V1}/cards/import`, { method: "POST", body: form })
  },
  export: () => download(`${V1}/cards/export`, "cards.csv"),
}

export const scp81API = {
  status: () => one<SCP81Status>(`${V1}/scp81`),
  sessions: (params?: Params) => many<SCP81Session>(`${V1}/scp81/sessions`, params),
}

export const cardGroupsAPI = {
  list: () => list<CardGroup>(`${V1}/card-groups`, { page_size: 100 }),
  get: (id: string) => one<CardGroup>(`${V1}/card-groups/${id}`),
  create: (body: { name: string; description?: string; rule?: CardGroupRule }) => post<CardGroup>(`${V1}/card-groups`, body),
  update: (id: string, body: { name?: string; description?: string; rule?: CardGroupRule }) => put<CardGroup>(`${V1}/card-groups/${id}`, body),
  delete: (id: string) => del(`${V1}/card-groups/${id}`),
  addMembers: (id: string, cardIds: string[]) => post(`${V1}/card-groups/${id}/members`, { card_ids: cardIds }),
  removeMembers: (id: string, cardIds: string[]) => del(`${V1}/card-groups/${id}/members`, { card_ids: cardIds }),
}

export const templatesAPI = {
  files: () => many<EFInfo>(`${V1}/files`),
  list: () => many<Template>(`${V1}/templates`),
  build: (id: string, params: Record<string, unknown>) => post<TemplateBuild>(`${V1}/templates/${id}/build`, { params }),
}

export const campaignsAPI = {
  list: (params?: Params) => list<Campaign>(`${V1}/campaigns`, params),
  get: (id: string) => one<Campaign>(`${V1}/campaigns/${id}`),
  create: (body: CreateCampaignBody) => post<Campaign>(`${V1}/campaigns`, body),
  cards: (id: string, params?: Params) => list<CampaignCard>(`${V1}/campaigns/${id}/cards`, params),
  start: (id: string) => post<Campaign>(`${V1}/campaigns/${id}/start`),
  pause: (id: string) => post<Campaign>(`${V1}/campaigns/${id}/pause`),
  resume: (id: string) => post<Campaign>(`${V1}/campaigns/${id}/resume`),
  abort: (id: string) => post<Campaign>(`${V1}/campaigns/${id}/abort`),
  retryFailed: (id: string) => post<Campaign>(`${V1}/campaigns/${id}/retry-failed`),
  setThrottle: (id: string, perSec: number | null) => put<Campaign>(`${V1}/campaigns/${id}/throttle`, { throttle_sms_per_sec: perSec }),
  setSchedule: (id: string, at: string | null) => put<Campaign>(`${V1}/campaigns/${id}/schedule`, { scheduled_at: at }),
  setSendWindow: (id: string, w: SendWindow | null) => put<Campaign>(`${V1}/campaigns/${id}/send-window`, { send_window: w }),
  approve: (id: string) => post<Campaign>(`${V1}/campaigns/${id}/approve`),
}

export const messagesAPI = {
  list: (params?: Params) => list<Message>(`${V1}/monitoring/messages`, params),
  get: (id: string) => one<Message>(`${V1}/monitoring/messages/${id}`),
}

export const scriptsAPI = {
  list: () => list<Script>(`${V1}/scripts`, { page_size: 100 }),
  get: (id: string) => one<Script>(`${V1}/scripts/${id}`),
  create: (body: { name: string; description?: string; target_tar: string; commands: string }) =>
    post<Script>(`${V1}/scripts`, body),
  update: (id: string, body: { name?: string; description?: string; target_tar?: string; commands?: string }) =>
    put<Script>(`${V1}/scripts/${id}`, body),
  delete: (id: string) => del(`${V1}/scripts/${id}`),
  versions: (id: string) => many<ScriptVersion>(`${V1}/scripts/${id}/versions`),
}

export const capsAPI = {
  list: () => list<CAPFile>(`${V1}/caps`, { page_size: 100 }),
  get: (id: string) => one<CAPFile>(`${V1}/caps/${id}`),
  upload: (file: File) => {
    const form = new FormData()
    form.append("file", file)
    return one<CAPFile>(`${V1}/caps/upload`, { method: "POST", body: form })
  },
  delete: (id: string) => del(`${V1}/caps/${id}`),
  preview: (id: string, maxBlockSize?: number) =>
    one<CAPPreview>(`${V1}/caps/${id}/apdu-preview`, { params: { max_block_size: maxBlockSize } }),
}

export const dashboardAPI = {
  kpis: () => one<DashboardKPIs>(`${V1}/dashboard/kpis`),
  activity: () => many<ActivityEntry>(`${V1}/dashboard/activity`),
  throughput: () => many<ThroughputPoint>(`${V1}/dashboard/sms-throughput`),
}

export const monitoringAPI = {
  health: () => one<Health>(`${V1}/monitoring/health`),
  errors: () => one<ErrorSummary>(`${V1}/monitoring/errors`),
}
