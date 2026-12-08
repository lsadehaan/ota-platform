// Client for the OTA Platform REST API v1. The console is served by the engine on the
// same origin, so every call is a relative /api/v1/... path.

import type {
  ActivityEntry,
  ApiKey,
  Application,
  ApplicationFields,
  Campaign,
  CampaignCard,
  CAPFile,
  CAPPreview,
  Card,
  CardCounter,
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
  Me,
  Message,
  Page,
  Preset,
  Profile,
  ProfileFields,
  Scope,
  SCP81Session,
  SCP81Status,
  Script,
  Template,
  TemplateBuild,
  ThroughputPoint,
} from "./types"

const KEY_STORAGE = "ota.console.apiKey"

export function getStoredKey(): string | null {
  if (typeof window === "undefined") return null
  return window.localStorage.getItem(KEY_STORAGE)
}

export function storeKey(key: string) {
  window.localStorage.setItem(KEY_STORAGE, key)
}

export function clearStoredKey() {
  window.localStorage.removeItem(KEY_STORAGE)
}

type UnauthorizedHandler = () => void
let unauthorizedHandler: UnauthorizedHandler | null = null

/** Called when the stored key is rejected (401); the auth provider returns to sign-in. */
export function setUnauthorizedHandler(fn: UnauthorizedHandler | null) {
  unauthorizedHandler = fn
}

export class ApiError extends Error {
  status: number
  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

/** A message for a person, from any thrown value. */
export function errorText(err: unknown): string {
  if (err instanceof ApiError) {
    if (err.status === 403) return `Your key does not allow this. ${err.message}`.trim()
    return err.message
  }
  if (err instanceof Error) return err.message
  return String(err)
}

type Params = Record<string, string | number | undefined | null>

interface RequestOptions {
  method?: string
  body?: unknown
  params?: Params
  key?: string
}

function buildURL(path: string, params?: Params): string {
  const url = new URL(path, window.location.origin)
  if (params) {
    for (const [k, v] of Object.entries(params)) {
      if (v !== undefined && v !== null && v !== "") url.searchParams.set(k, String(v))
    }
  }
  return url.pathname + url.search
}

async function send(path: string, opts: RequestOptions = {}): Promise<Response> {
  const key = opts.key ?? getStoredKey()
  const headers: Record<string, string> = { Accept: "application/json" }
  if (key) headers["Authorization"] = `Bearer ${key}`
  let body: BodyInit | undefined
  if (opts.body instanceof FormData) {
    body = opts.body
  } else if (opts.body !== undefined) {
    headers["Content-Type"] = "application/json"
    body = JSON.stringify(opts.body)
  }
  let res: Response
  try {
    res = await fetch(buildURL(path, opts.params), { method: opts.method ?? "GET", headers, body })
  } catch {
    throw new ApiError(0, "The engine could not be reached. Check the network connection.")
  }
  if (!res.ok) {
    let message = res.statusText || `Request failed (${res.status})`
    try {
      const json = await res.json()
      if (json && typeof json.error === "string" && json.error) message = json.error
    } catch {
      // body was not JSON
    }
    if (res.status === 401 && opts.key === undefined) {
      unauthorizedHandler?.()
    }
    throw new ApiError(res.status, message)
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

/** Fetches a file with the key and saves it in the browser. */
export async function download(path: string, filename: string) {
  const res = await send(path)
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
  me: (key?: string) => one<Me>(`${V1}/me`, { key }),
}

export const keysAPI = {
  list: () => list<ApiKey>(`${V1}/keys`, { page_size: 100 }),
  create: (body: { name: string; scope: Scope }) => post<CreatedApiKey>(`${V1}/keys`, body),
  revoke: (id: string) => del<ApiKey>(`${V1}/keys/${id}`),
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
  counters: (id: string) => many<CardCounter>(`${V1}/cards/${id}/counters`),
  keys: (id: string) => many<CardKeyInfo>(`${V1}/cards/${id}/keys`),
  scp81: (id: string) => one<CardSCP81>(`${V1}/cards/${id}/scp81`),
  messages: (id: string, params?: Params) => list<Message>(`${V1}/cards/${id}/messages`, params),
  import: (file: File) => {
    const form = new FormData()
    form.append("file", file)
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
  create: (body: { name: string; description?: string }) => post<CardGroup>(`${V1}/card-groups`, body),
  update: (id: string, body: { name: string; description?: string }) => put<CardGroup>(`${V1}/card-groups/${id}`, body),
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
