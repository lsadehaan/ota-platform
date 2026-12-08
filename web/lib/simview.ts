// Client for the read-only SIM view lab service (no auth, CORS enabled).

import type { SimCardDetail, SimCardSummary } from "./types"

async function getData<T>(url: string): Promise<T> {
  let res: Response
  try {
    res = await fetch(url, { cache: "no-store" })
  } catch {
    throw new Error("The SIM view service could not be reached.")
  }
  if (!res.ok) {
    let msg = `SIM view answered ${res.status}`
    try {
      const j = await res.json()
      if (j?.error) msg = j.error
    } catch {
      // not JSON
    }
    throw new Error(msg)
  }
  const json = await res.json()
  return json.data as T
}

export const simViewAPI = {
  cards: (base: string) => getData<SimCardSummary[]>(`${base}/api/cards`),
  card: (base: string, id: string) => getData<SimCardDetail>(`${base}/api/cards/${encodeURIComponent(id)}`),
}
