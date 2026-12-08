"use client"

import React, { createContext, useCallback, useContext, useEffect, useState } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { ApiError, authAPI, clearStoredKey, getStoredKey, setUnauthorizedHandler, storeKey } from "./api"
import { scopeAllows } from "./format"
import type { Me, Scope } from "./types"

type AuthState =
  | { status: "loading" }
  | { status: "signed-out"; reason?: string }
  | { status: "signed-in"; me: Me }

interface AuthContextValue {
  state: AuthState
  me: Me | null
  can: (need: Scope) => boolean
  signIn: (key: string) => Promise<void>
  signOut: () => void
}

const AuthContext = createContext<AuthContextValue | null>(null)

export function AuthProvider({ children }: { children: React.ReactNode }) {
  const [state, setState] = useState<AuthState>({ status: "loading" })
  const queryClient = useQueryClient()

  const expire = useCallback(
    (reason?: string) => {
      clearStoredKey()
      queryClient.clear()
      setState({ status: "signed-out", reason })
    },
    [queryClient]
  )

  useEffect(() => {
    setUnauthorizedHandler(() => expire("The engine no longer accepts this key. Sign in again."))
    return () => setUnauthorizedHandler(null)
  }, [expire])

  useEffect(() => {
    const key = getStoredKey()
    if (!key) {
      setState({ status: "signed-out" })
      return
    }
    authAPI
      .me(key)
      .then((me) => setState({ status: "signed-in", me }))
      .catch((err) => {
        if (err instanceof ApiError && err.status === 401) {
          expire("The engine no longer accepts this key. Sign in again.")
        } else {
          setState({ status: "signed-out", reason: err instanceof Error ? err.message : String(err) })
        }
      })
  }, [expire])

  const signIn = useCallback(async (key: string) => {
    const trimmed = key.trim()
    const me = await authAPI.me(trimmed)
    storeKey(trimmed)
    setState({ status: "signed-in", me })
  }, [])

  const signOut = useCallback(() => expire(), [expire])

  const me = state.status === "signed-in" ? state.me : null
  const can = useCallback((need: Scope) => scopeAllows(me?.scope, need), [me])

  return <AuthContext.Provider value={{ state, me, can, signIn, signOut }}>{children}</AuthContext.Provider>
}

export function useAuth(): AuthContextValue {
  const ctx = useContext(AuthContext)
  if (!ctx) throw new Error("useAuth outside AuthProvider")
  return ctx
}
