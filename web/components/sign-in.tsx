"use client"

import React, { useState } from "react"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { ApiError } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { useConfig } from "@/lib/config"

const MIN_PASSWORD = 12

function Frame({ title, description, children }: { title: string; description: React.ReactNode; children: React.ReactNode }) {
  const config = useConfig()
  return (
    <div className="flex min-h-screen items-center justify-center p-4">
      <Card className="w-full max-w-md">
        <CardHeader>
          <p className="kicker">{config.product_name}</p>
          <CardTitle>{title}</CardTitle>
          <CardDescription>{description}</CardDescription>
        </CardHeader>
        <CardContent>{children}</CardContent>
      </Card>
    </div>
  )
}

function Field({
  id,
  label,
  type = "text",
  value,
  onChange,
  autoComplete,
  autoFocus,
  help,
}: {
  id: string
  label: string
  type?: string
  value: string
  onChange: (v: string) => void
  autoComplete?: string
  autoFocus?: boolean
  help?: string
}) {
  return (
    <div className="space-y-2">
      <Label htmlFor={id}>{label}</Label>
      <Input
        id={id}
        type={type}
        autoComplete={autoComplete}
        autoFocus={autoFocus}
        value={value}
        onChange={(e) => onChange(e.target.value)}
        aria-describedby={help ? `${id}-help` : undefined}
      />
      {help && (
        <p id={`${id}-help`} className="text-xs text-muted-foreground">
          {help}
        </p>
      )}
    </div>
  )
}

function useSubmit(run: () => Promise<void>, describe: (err: unknown) => string) {
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  async function submit(e: React.FormEvent) {
    e.preventDefault()
    setBusy(true)
    setError(null)
    try {
      await run()
    } catch (err) {
      setError(describe(err))
    } finally {
      setBusy(false)
    }
  }
  return { error, busy, submit, setError }
}

const message = (err: unknown) => (err instanceof Error ? err.message : String(err))

export function SignIn({ reason }: { reason?: string }) {
  const { signIn } = useAuth()
  const [username, setUsername] = useState("")
  const [password, setPassword] = useState("")
  const { error, busy, submit } = useSubmit(
    () => signIn(username, password),
    (err) => (err instanceof ApiError && err.status === 401 ? "The user name or password is wrong." : message(err))
  )
  return (
    <Frame title="Sign in" description="Use the account an admin created for you.">
      <form onSubmit={submit} className="space-y-4">
        {reason && !error && <p className="notice-warn">{reason}</p>}
        <Field id="username" label="User name" value={username} onChange={setUsername} autoComplete="username" autoFocus />
        <Field id="password" label="Password" type="password" value={password} onChange={setPassword} autoComplete="current-password" />
        {error && (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        )}
        <Button type="submit" className="w-full" disabled={busy || !username || !password}>
          {busy ? "Checking" : "Sign in"}
        </Button>
      </form>
    </Frame>
  )
}

/** A new installation: the first admin, created with the engine's API key. */
export function FirstAdmin() {
  const { setup } = useAuth()
  const [apiKey, setApiKey] = useState("")
  const [username, setUsername] = useState("")
  const [displayName, setDisplayName] = useState("")
  const [password, setPassword] = useState("")
  const [again, setAgain] = useState("")
  const { error, busy, submit, setError } = useSubmit(
    () => setup({ api_key: apiKey.trim(), username, display_name: displayName, password }),
    message
  )
  return (
    <Frame
      title="Create the first admin"
      description="This engine has no users yet. Enter its API key (API_KEY in the engine's settings) and choose the first admin's account."
    >
      <form
        onSubmit={(e) => {
          if (password !== again) {
            e.preventDefault()
            setError("The two passwords differ.")
            return
          }
          void submit(e)
        }}
        className="space-y-4"
      >
        <Field id="api-key" label="Engine API key" type="password" value={apiKey} onChange={setApiKey} autoComplete="off" autoFocus />
        <Field id="username" label="User name" value={username} onChange={setUsername} autoComplete="username" help="Lower-case letters, digits and . _ @ -" />
        <Field id="display-name" label="Full name" value={displayName} onChange={setDisplayName} autoComplete="name" />
        <Field
          id="password"
          label="Password"
          type="password"
          value={password}
          onChange={setPassword}
          autoComplete="new-password"
          help={`At least ${MIN_PASSWORD} characters.`}
        />
        <Field id="password-again" label="Password again" type="password" value={again} onChange={setAgain} autoComplete="new-password" />
        {error && (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        )}
        <Button type="submit" className="w-full" disabled={busy || !apiKey || !username || password.length < MIN_PASSWORD}>
          {busy ? "Creating" : "Create admin and sign in"}
        </Button>
      </form>
    </Frame>
  )
}

/** After an admin set the password: the user chooses their own before going on. */
export function ChangePassword({ forced, onDone }: { forced?: boolean; onDone?: () => void }) {
  const { changePassword, signOut } = useAuth()
  const [current, setCurrent] = useState("")
  const [next, setNext] = useState("")
  const [again, setAgain] = useState("")
  const { error, busy, submit, setError } = useSubmit(async () => {
    await changePassword(current, next)
    onDone?.()
  }, message)
  const form = (
    <form
      onSubmit={(e) => {
        if (next !== again) {
          e.preventDefault()
          setError("The two new passwords differ.")
          return
        }
        void submit(e)
      }}
      className="space-y-4"
    >
      <Field id="current" label="Current password" type="password" value={current} onChange={setCurrent} autoComplete="current-password" autoFocus />
      <Field id="new" label="New password" type="password" value={next} onChange={setNext} autoComplete="new-password" help={`At least ${MIN_PASSWORD} characters.`} />
      <Field id="again" label="New password again" type="password" value={again} onChange={setAgain} autoComplete="new-password" />
      {error && (
        <p role="alert" className="text-sm text-destructive">
          {error}
        </p>
      )}
      <div className="flex gap-2">
        <Button type="submit" disabled={busy || !current || next.length < MIN_PASSWORD}>
          {busy ? "Saving" : "Change password"}
        </Button>
        {forced && (
          <Button type="button" variant="ghost" onClick={() => void signOut()}>
            Sign out
          </Button>
        )}
      </div>
    </form>
  )
  if (!forced) return form
  return (
    <Frame title="Choose your password" description="An admin set your password. Choose your own before you go on.">
      {form}
    </Frame>
  )
}
