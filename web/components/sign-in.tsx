"use client"

import React, { useState } from "react"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { ApiError } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { useConfig } from "@/lib/config"

export function SignIn({ reason }: { reason?: string }) {
  const { signIn } = useAuth()
  const config = useConfig()
  const [key, setKey] = useState("")
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)

  async function submit(e: React.FormEvent) {
    e.preventDefault()
    if (!key.trim()) {
      setError("Enter an API key.")
      return
    }
    setBusy(true)
    setError(null)
    try {
      await signIn(key)
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        setError("The engine does not know this key, or it was revoked.")
      } else {
        setError(err instanceof Error ? err.message : String(err))
      }
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="flex min-h-screen items-center justify-center bg-muted/40 p-4">
      <Card className="w-full max-w-md">
        <CardHeader>
          <CardTitle>{config.product_name}</CardTitle>
          <CardDescription>Sign in with an API key. An administrator creates keys on the API keys page.</CardDescription>
        </CardHeader>
        <CardContent>
          <form onSubmit={submit} className="space-y-4">
            {reason && !error && (
              <p className="rounded-md border border-amber-200 bg-amber-50 p-3 text-sm text-amber-900">{reason}</p>
            )}
            <div className="space-y-2">
              <Label htmlFor="api-key">API key</Label>
              <Input
                id="api-key"
                type="password"
                autoComplete="off"
                autoFocus
                value={key}
                onChange={(e) => setKey(e.target.value)}
                aria-invalid={error ? true : undefined}
                aria-describedby={error ? "api-key-error" : "api-key-help"}
              />
              <p id="api-key-help" className="text-xs text-muted-foreground">
                The key is kept in this browser until you sign out.
              </p>
            </div>
            {error && (
              <p id="api-key-error" role="alert" className="text-sm text-destructive">
                {error}
              </p>
            )}
            <Button type="submit" className="w-full" disabled={busy}>
              {busy ? "Checking" : "Sign in"}
            </Button>
          </form>
        </CardContent>
      </Card>
    </div>
  )
}
