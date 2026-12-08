"use client"

import React, { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Plus } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { CopyButton, ErrorBox, FieldError, Help, NativeSelect, PageHeader, StatusPill } from "@/components/common"
import { RequireScope } from "@/components/require-scope"
import { keysAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { formatDateTime, SCOPE_HELP } from "@/lib/format"
import type { CreatedApiKey, Scope } from "@/lib/types"

function CreateKey({ onCreated }: { onCreated: (k: CreatedApiKey) => void }) {
  const qc = useQueryClient()
  const [name, setName] = useState("")
  const [scope, setScope] = useState<Scope>("operate")
  const [tried, setTried] = useState(false)
  const create = useMutation({
    mutationFn: () => keysAPI.create({ name: name.trim(), scope }),
    onSuccess: (k) => {
      qc.invalidateQueries({ queryKey: ["keys"] })
      setName("")
      setTried(false)
      onCreated(k)
    },
  })
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">New key</CardTitle>
      </CardHeader>
      <CardContent>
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
            <Input id="key-name" value={name} onChange={(e) => setName(e.target.value)} placeholder="e.g. lab-operator" />
            <FieldError message={tried && !name.trim() ? "Give the key a name, e.g. who or what uses it." : null} />
          </div>
          <div className="w-72 space-y-1.5">
            <Label htmlFor="key-scope">Scope</Label>
            <NativeSelect id="key-scope" value={scope} onChange={(e) => setScope(e.target.value as Scope)} aria-describedby="key-scope-help">
              <option value="read">read</option>
              <option value="operate">operate</option>
              <option value="admin">admin</option>
            </NativeSelect>
            <Help id="key-scope-help">{SCOPE_HELP[scope]}</Help>
          </div>
          <Button type="submit" className="mt-7" disabled={create.isPending}>
            <Plus className="mr-2 h-4 w-4" /> Create key
          </Button>
        </form>
        {create.error && <ErrorBox className="mt-4" error={create.error} />}
      </CardContent>
    </Card>
  )
}

function KeysList() {
  const qc = useQueryClient()
  const { me } = useAuth()
  const [created, setCreated] = useState<CreatedApiKey | null>(null)
  const keys = useQuery({ queryKey: ["keys"], queryFn: keysAPI.list })
  const revoke = useMutation({
    mutationFn: (id: string) => keysAPI.revoke(id),
    onSettled: () => qc.invalidateQueries({ queryKey: ["keys"] }),
  })

  return (
    <div className="space-y-6">
      <PageHeader title="API keys" description="Keys sign in to this console and to the API. Only a hash of each key is stored." />
      <CreateKey onCreated={setCreated} />
      <ErrorBox error={keys.error ?? revoke.error} />
      <div className="rounded-md border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Name</TableHead>
              <TableHead>Scope</TableHead>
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
                <TableCell className="font-medium">
                  {k.name}
                  {me?.id === k.id && <span className="ml-2 text-xs text-muted-foreground">(this session)</span>}
                </TableCell>
                <TableCell>{k.scope}</TableCell>
                <TableCell className="font-mono text-xs">{k.prefix}…</TableCell>
                <TableCell className="text-sm">{formatDateTime(k.created_at)}</TableCell>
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
                        const own = me?.id === k.id ? " You are signed in with this key and will be signed out." : ""
                        if (window.confirm(`Revoke the key "${k.name}"? Anything using it stops working.${own}`)) revoke.mutate(k.id)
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
      <p className="text-xs text-muted-foreground">The bootstrap key from the engine&apos;s API_KEY setting is not listed and cannot be revoked here.</p>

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
          <p className="text-sm">Scope: {created?.scope}</p>
          <DialogFooter>
            <Button onClick={() => setCreated(null)}>I have copied the key</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}

export default function KeysPage() {
  return (
    <RequireScope scope="admin">
      <KeysList />
    </RequireScope>
  )
}
