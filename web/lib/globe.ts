// Console side of the campaign globe: simulations and location tables, for the
// signed-in user. The globe itself is the custom element in widgets/.

import { ApiError, buildURL } from "./api"
import type { IssueSpec, Simulation, LocationTables, ImportResult } from "@/widgets/model"

export * from "@/widgets/model"

const V1 = "/api/v1"

async function call<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = {
    Accept: "application/json",
    "X-Requested-With": "ota-console",
    ...(init.headers as Record<string, string>),
  }
  let res: Response
  try {
    res = await fetch(buildURL(path), { ...init, headers, credentials: "same-origin" })
  } catch {
    throw new ApiError(0, "The engine could not be reached. Check the network connection.")
  }
  const text = await res.text()
  let json: any = null
  try {
    json = text ? JSON.parse(text) : null
  } catch {
    // not JSON
  }
  if (!res.ok) {
    const msg = json?.details?.length ? `${json.error} ${json.details.join(" ")}` : json?.error
    throw new ApiError(res.status, msg || res.statusText || `Request failed (${res.status})`)
  }
  return json as T
}

const json = (body: unknown): RequestInit => ({
  method: "POST",
  body: JSON.stringify(body),
  headers: { "Content-Type": "application/json" },
})

export const simulationsAPI = {
  list: () => call<{ data: Simulation[] }>(`${V1}/simulations`).then((r) => r.data),
  create: (body: { name: string; sims: number; rate_per_sec: number; start_percent: number; issues: IssueSpec[] }) =>
    call<{ data: Simulation }>(`${V1}/simulations`, json(body)).then((r) => r.data),
  pause: (id: string) => call<{ data: Simulation }>(`${V1}/simulations/${id}/pause`, json({})).then((r) => r.data),
  resume: (id: string) => call<{ data: Simulation }>(`${V1}/simulations/${id}/resume`, json({})).then((r) => r.data),
  addIssue: (id: string, issue: IssueSpec) =>
    call<{ data: Simulation }>(`${V1}/simulations/${id}/issues`, json(issue)).then((r) => r.data),
  delete: (id: string) => call(`${V1}/simulations/${id}`, { method: "DELETE" }),
}

export const locationsAPI = {
  tables: () => call<{ data: LocationTables }>(`${V1}/locations`).then((r) => r.data),
  switches: () =>
    call<{ data: { gt_prefix: string; name: string; region: string; lat: number; lon: number }[] }>(
      `${V1}/locations/switches`
    ).then((r) => r.data),
  upload: (which: "switches" | "cells", file: File) => {
    const form = new FormData()
    form.append("file", file)
    return call<{ data: ImportResult }>(`${V1}/locations/${which}`, { method: "POST", body: form }).then((r) => r.data)
  },
}

