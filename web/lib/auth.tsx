"use client"

import React, { createContext, useCallback, useContext, useEffect, useState } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { ApiError, authAPI, setUnauthorizedHandler } from "./api"
import type { Me, Permission } from "./types"

type AuthState =
  | { status: "loading" }
  | { status: "signed-out"; reason?: string; setup: boolean }
  | { status: "signed-in"; me: Me }

interface AuthContextValue {
  state: AuthState
  me: Me | null
  can: (need: Permission) => boolean
  signIn: (username: string, password: string) => Promise<void>
  setup: (body: { api_key: string; username: string; display_name: string; password: string }) => Promise<void>
  changePassword: (current: string, next: string) => Promise<void>
  signOut: () => Promise<void>
}

const AuthContext = createContext<AuthContextValue | null>(null)

/** The signed-in user: from the session cookie, or from the IDNTEQ console's proxy. */
export function AuthProvider({ children }: { children: React.ReactNode }) {
  const [state, setState] = useState<AuthState>({ status: "loading" })
  const queryClient = useQueryClient()

  const signedOut = useCallback(
    async (reason?: string) => {
      queryClient.clear()
      let setup = false
      try {
        setup = !(await authAPI.status()).users
      } catch {
        // the sign-in form says what is wrong when it is used
      }
      setState({ status: "signed-out", reason, setup })
    },
    [queryClient]
  )

  useEffect(() => {
    setUnauthorizedHandler(() => void signedOut("Your session has ended. Sign in again."))
    return () => setUnauthorizedHandler(null)
  }, [signedOut])

  useEffect(() => {
    authAPI
      .me()
      .then((me) => setState({ status: "signed-in", me }))
      .catch((err) => {
        if (err instanceof ApiError && (err.status === 401 || err.status === 403)) void signedOut()
        else void signedOut(err instanceof Error ? err.message : String(err))
      })
  }, [signedOut])

  const signIn = useCallback(async (username: string, password: string) => {
    const me = await authAPI.signIn(username.trim(), password)
    setState({ status: "signed-in", me })
  }, [])

  const setup = useCallback(async (body: { api_key: string; username: string; display_name: string; password: string }) => {
    const me = await authAPI.setup(body)
    setState({ status: "signed-in", me })
  }, [])

  const changePassword = useCallback(async (current: string, next: string) => {
    const me = await authAPI.changePassword(current, next)
    setState({ status: "signed-in", me })
  }, [])

  const signOut = useCallback(async () => {
    try {
      await authAPI.signOut()
    } finally {
      await signedOut()
    }
  }, [signedOut])

  const me = state.status === "signed-in" ? state.me : null
  const can = useCallback((need: Permission) => !!me?.permissions?.includes(need), [me])

  return (
    <AuthContext.Provider value={{ state, me, can, signIn, setup, changePassword, signOut }}>{children}</AuthContext.Provider>
  )
}

export function useAuth(): AuthContextValue {
  const ctx = useContext(AuthContext)
  if (!ctx) throw new Error("useAuth outside AuthProvider")
  return ctx
}
