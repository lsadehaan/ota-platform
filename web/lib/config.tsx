"use client"

import React, { createContext, useContext, useEffect, useState } from "react"
import type { RuntimeConfig } from "./types"
import { BASE } from "./base"

const DEFAULTS: RuntimeConfig = { product_name: "OTA Platform", sim_view_url: "", lab: false, message_retention_days: 0 }

interface ConfigValue extends RuntimeConfig {
  loaded: boolean
  /** Base URL of the SIM view service, or "" when it is not configured. */
  simViewBase: string
}

const ConfigContext = createContext<ConfigValue>({ ...DEFAULTS, loaded: false, simViewBase: "" })

/** `:8811` means the console's own hostname on another port. */
export function resolveSimViewBase(raw: string): string {
  const v = (raw || "").trim()
  if (!v) return ""
  if (v.startsWith(":")) {
    return `${window.location.protocol}//${window.location.hostname}${v}`.replace(/\/$/, "")
  }
  return v.replace(/\/$/, "")
}

export function ConfigProvider({ children }: { children: React.ReactNode }) {
  const [config, setConfig] = useState<ConfigValue>({ ...DEFAULTS, loaded: false, simViewBase: "" })

  useEffect(() => {
    let cancelled = false
    fetch(`${BASE}/config.json`, { cache: "no-store" })
      .then((r) => (r.ok ? r.json() : {}))
      .catch(() => ({}))
      .then((raw: Partial<RuntimeConfig>) => {
        if (cancelled) return
        const merged: RuntimeConfig = {
          product_name: raw.product_name || DEFAULTS.product_name,
          sim_view_url: typeof raw.sim_view_url === "string" ? raw.sim_view_url : "",
          lab: Boolean(raw.lab),
          message_retention_days: Number(raw.message_retention_days) || 0,
        }
        setConfig({ ...merged, loaded: true, simViewBase: resolveSimViewBase(merged.sim_view_url) })
        document.title = merged.product_name
      })
    return () => {
      cancelled = true
    }
  }, [])

  return <ConfigContext.Provider value={config}>{children}</ConfigContext.Provider>
}

export function useConfig(): ConfigValue {
  return useContext(ConfigContext)
}
