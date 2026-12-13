"use client"

import React, { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Plus } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { CopyButton, ErrorBox, FieldError, Help, NativeSelect, PageHeader, StatusPill } from "@/components/common"
import { RequirePermission } from "@/components/require-permission"
import { keysAPI, usersAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { formatDateTime, ROLE_HELP, ROLE_LABEL, ROLES } from "@/lib/format"
import type { CreatedApiKey, Role, User } from "@/lib/types"

const MIN_PASSWORD = 12

function RoleSelect({ id, value, onChange }: { id: string; value: Role; onChange: (r: Role) => void }) {
  return (
    <>
      <NativeSelect id={id} value={value} onChange={(e) => onChange(e.target.value as Role)} aria-describedby={`${id}-help`}>
        {ROLES.map((r) => (
          <option key={r} value={r}>
            {ROLE_LABEL[r]}
          </option>
        ))}
      </NativeSelect>
      <Help id={`${id}-help`}>{ROLE_HELP[value]}</Help>
    </>
  )
}

// ---- users

function NewUser() {
  const qc = useQueryClient()
  const [username, setUsername] = useState("")
  const [displayName, setDisplayName] = useState("")
  const [role, setRole] = useState<Role>("operator")
  const [password, setPassword] = useState("")
  const [tried, setTried] = useState(false)
  const create = useMutation({
    mutationFn: () => usersAPI.create({ username: username.trim(), display_name: displayName.trim(), role, password }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["users"] })
      setUsername("")
      setDisplayName("")
      setPassword("")
      setTried(false)
    },
  })
  const problems = {
    username: username.trim() ? null : "Give the user a name to sign in with.",
    password: password.length >= MIN_PASSWORD ? null : `At least ${MIN_PASSWORD} characters.`,
  }
  return (
    <form
      className="grid gap-4 md:grid-cols-[1fr_1fr_1fr_1fr_auto]"
      onSubmit={(e) => {
        e.preventDefault()
        setTried(true)
        if (!problems.username && !problems.password) create.mutate()
      }}
    >
      <div className="space-y-1.5">
        <Label htmlFor="user-name">User name</Label>
        <Input id="user-name" autoComplete="off" value={username} onChange={(e) => setUsername(e.target.value)} placeholder="e.g. maria.silva" />
        <FieldError message={tried ? problems.username : null} />
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="user-display">Full name</Label>
        <Input id="user-display" autoComplete="off" value={displayName} onChange={(e) => setDisplayName(e.target.value)} />
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="user-role">Role</Label>
        <RoleSelect id="user-role" value={role} onChange={setRole} />
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="user-password">First password</Label>
        <Input id="user-password" type="password" autoComplete="new-password" value={password} onChange={(e) => setPassword(e.target.value)} />
        <Help>The user chooses a new one at the first sign-in.</Help>
        <FieldError message={tried ? problems.password : null} />
      </div>
      <Button type="submit" className="mt-6" disabled={create.isPending}>
        <Plus className="mr-2 h-4 w-4" /> Add user
      </Button>
      {create.error && <ErrorBox className="md:col-span-5" error={create.error} />}
    </form>
  )
}

function UserRow({ u }: { u: User }) {
  const qc = useQueryClient()
  const { me } = useAuth()
  const [resetting, setResetting] = useState(false)
  const [password, setPassword] = useState("")
  const update = useMutation({
    mutationFn: (body: { role?: Role; disabled?: boolean; password?: string }) => usersAPI.update(u.id, body),
    onSuccess: () => {
      setResetting(false)
      setPassword("")
    },
    onSettled: () => qc.invalidateQueries({ queryKey: ["users"] }),
  })
  const self = me?.kind === "user" && me.id === u.id
  return (
    <>
      <TableRow className={u.disabled_at ? "opacity-60" : undefined}>
        <TableCell className="font-medium">
          {u.username}
          {self && <span className="ml-2 text-xs text-muted-foreground">(you)</span>}
          {u.display_name && <div className="text-xs text-muted-foreground">{u.display_name}</div>}
        </TableCell>
        <TableCell>
          <NativeSelect
            aria-label={`Role of ${u.username}`}
            value={u.role}
            disabled={update.isPending || !!u.disabled_at}
            onChange={(e) => {
              const role = e.target.value as Role
              if (window.confirm(`Give ${u.username} the role ${ROLE_LABEL[role]}? They are signed out everywhere.`)) update.mutate({ role })
            }}
          >
            {ROLES.map((r) => (
              <option key={r} value={r}>
                {ROLE_LABEL[r]}
              </option>
            ))}
          </NativeSelect>
        </TableCell>
        <TableCell className="text-sm">{formatDateTime(u.last_sign_in_at)}</TableCell>
        <TableCell className="text-sm">
          {formatDateTime(u.created_at)}
          {u.created_by && <div className="text-xs text-muted-foreground">by {u.created_by}</div>}
        </TableCell>
        <TableCell>
          {u.disabled_at ? (
            <StatusPill tone="neutral">Disabled</StatusPill>
          ) : u.must_change_password ? (
            <StatusPill tone="warning">New password due</StatusPill>
          ) : (
            <StatusPill tone="success">Active</StatusPill>
          )}
        </TableCell>
        <TableCell className="space-x-2 whitespace-nowrap text-right">
          {!u.disabled_at && (
            <Button variant="outline" size="sm" onClick={() => setResetting((v) => !v)}>
              Reset password
            </Button>
          )}
          {!self && (
            <Button
              variant="outline"
              size="sm"
              disabled={update.isPending}
              onClick={() => {
                const disabled = !u.disabled_at
                if (!disabled || window.confirm(`Disable ${u.username}? They are signed out and cannot sign in.`)) update.mutate({ disabled })
              }}
            >
              {u.disabled_at ? "Enable" : "Disable"}
            </Button>
          )}
        </TableCell>
      </TableRow>
      {(resetting || update.error) && (
        <TableRow>
          <TableCell colSpan={6}>
            {resetting && (
              <form
                className="flex flex-wrap items-end gap-3"
                onSubmit={(e) => {
                  e.preventDefault()
                  if (password.length >= MIN_PASSWORD) update.mutate({ password })
                }}
              >
                <div className="space-y-1.5">
                  <Label htmlFor={`reset-${u.id}`}>New password for {u.username}</Label>
                  <Input id={`reset-${u.id}`} type="password" autoComplete="new-password" value={password} onChange={(e) => setPassword(e.target.value)} />
                </div>
                <Button type="submit" size="sm" disabled={password.length < MIN_PASSWORD || update.isPending}>
                  Set password
                </Button>
                <Help>At least {MIN_PASSWORD} characters. The user is signed out and chooses a new one at the next sign-in.</Help>
              </form>
            )}
            <ErrorBox error={update.error} />
          </TableCell>
        </TableRow>
      )}
    </>
  )
}

function UsersSection() {
  const users = useQuery({ queryKey: ["users"], queryFn: usersAPI.list })
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">People</CardTitle>
        <CardDescription>Each person signs in with their own account, so the audit trail names who did what. Users are disabled, never deleted.</CardDescription>
      </CardHeader>
      <CardContent className="space-y-6">
        <NewUser />
        <ErrorBox error={users.error} />
        <div className="rounded-md border">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>User</TableHead>
                <TableHead>Role</TableHead>
                <TableHead>Last sign-in</TableHead>
                <TableHead>Added</TableHead>
                <TableHead>State</TableHead>
                <TableHead />
              </TableRow>
            </TableHeader>
            <TableBody>
              {(users.data ?? []).map((u) => (
                <UserRow key={u.id} u={u} />
              ))}
            </TableBody>
          </Table>
        </div>
      </CardContent>
    </Card>
  )
}

// ---- API keys

function NewKey({ onCreated }: { onCreated: (k: CreatedApiKey) => void }) {
  const qc = useQueryClient()
  const [name, setName] = useState("")
  const [role, setRole] = useState<Role>("operator")
  const [tried, setTried] = useState(false)
  const create = useMutation({
    mutationFn: () => keysAPI.create({ name: name.trim(), role }),
    onSuccess: (k) => {
      qc.invalidateQueries({ queryKey: ["keys"] })
      setName("")
      setTried(false)
      onCreated(k)
    },
  })
  return (
    <form
      className="flex flex-wrap items-start gap-4"
      onSubmit={(e) => {
        e.preventDefault()
        setTried(true)
        if (name.trim()) create.mutate()
      }}
    >
      <div className="w-64 space-y-1.5">
        <Label htmlFor="key-name">Name</Label>
        <Input id="key-name" value={name} onChange={(e) => setName(e.target.value)} placeholder="e.g. billing-export" />
        <FieldError message={tried && !name.trim() ? "Name the system that uses the key." : null} />
      </div>
      <div className="w-80 space-y-1.5">
        <Label htmlFor="key-role">Role</Label>
        <RoleSelect id="key-role" value={role} onChange={setRole} />
      </div>
      <Button type="submit" className="mt-6" disabled={create.isPending}>
        <Plus className="mr-2 h-4 w-4" /> Create key
      </Button>
      {create.error && <ErrorBox className="w-full" error={create.error} />}
    </form>
  )
}

function KeysSection() {
  const qc = useQueryClient()
  const [created, setCreated] = useState<CreatedApiKey | null>(null)
  const keys = useQuery({ queryKey: ["keys"], queryFn: keysAPI.list })
  const revoke = useMutation({
    mutationFn: (id: string) => keysAPI.revoke(id),
    onSettled: () => qc.invalidateQueries({ queryKey: ["keys"] }),
  })
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">API keys</CardTitle>
        <CardDescription>For other systems that call the API. Only a hash of each key is stored.</CardDescription>
      </CardHeader>
      <CardContent className="space-y-6">
        <NewKey onCreated={setCreated} />
        <ErrorBox error={keys.error ?? revoke.error} />
        <div className="rounded-md border">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Name</TableHead>
                <TableHead>Role</TableHead>
                <TableHead>Starts with</TableHead>
                <TableHead>Created</TableHead>
                <TableHead>Last used</TableHead>
                <TableHead>State</TableHead>
                <TableHead />
              </TableRow>
            </TableHeader>
            <TableBody>
              {(keys.data?.data ?? []).map((k) => (
                <TableRow key={k.id}>
                  <TableCell className="font-medium">{k.name}</TableCell>
                  <TableCell>{ROLE_LABEL[k.role]}</TableCell>
                  <TableCell className="font-mono text-xs">{k.prefix}…</TableCell>
                  <TableCell className="text-sm">
                    {formatDateTime(k.created_at)}
                    {k.created_by && <div className="text-xs text-muted-foreground">by {k.created_by}</div>}
                  </TableCell>
                  <TableCell className="text-sm">{formatDateTime(k.last_used_at)}</TableCell>
                  <TableCell>
                    {k.revoked_at ? (
                      <StatusPill tone="neutral">Revoked {formatDateTime(k.revoked_at)}</StatusPill>
                    ) : (
                      <StatusPill tone="success">Active</StatusPill>
                    )}
                  </TableCell>
                  <TableCell className="text-right">
                    {!k.revoked_at && (
                      <Button
                        variant="outline"
                        size="sm"
                        disabled={revoke.isPending}
                        onClick={() => {
                          if (window.confirm(`Revoke the key "${k.name}"? Anything using it stops working.`)) revoke.mutate(k.id)
                        }}
                      >
                        Revoke
                      </Button>
                    )}
                  </TableCell>
                </TableRow>
              ))}
              {keys.data && keys.data.data.length === 0 && (
                <TableRow>
                  <TableCell colSpan={7} className="text-muted-foreground">
                    No keys yet.
                  </TableCell>
                </TableRow>
              )}
            </TableBody>
          </Table>
        </div>
        <p className="text-xs text-muted-foreground">The engine&apos;s own API_KEY is not listed and cannot be revoked here.</p>
      </CardContent>

      <Dialog open={!!created} onOpenChange={(o) => !o && setCreated(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Key &quot;{created?.name}&quot; created</DialogTitle>
            <DialogDescription>
              Copy the key now. It is shown only this once; the engine keeps only a hash. If it is lost, revoke it and create a new one.
            </DialogDescription>
          </DialogHeader>
          <div className="flex items-center gap-2 rounded-md border bg-muted p-3">
            <code className="flex-1 break-all font-mono text-sm">{created?.key}</code>
            {created && <CopyButton value={created.key} label="Copy the key" />}
          </div>
          <p className="text-sm">Role: {created ? ROLE_LABEL[created.role] : ""}</p>
          <DialogFooter>
            <Button onClick={() => setCreated(null)}>I have copied the key</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </Card>
  )
}

export default function AccessPage() {
  return (
    <RequirePermission need="admin">
      <div className="space-y-6">
        <PageHeader title="Users and API keys" description="Who may sign in and what each role may do." />
        <UsersSection />
        <KeysSection />
      </div>
    </RequirePermission>
  )
}
