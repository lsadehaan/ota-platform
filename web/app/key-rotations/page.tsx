"use client"

import React, { useMemo, useState } from "react"
import Link from "next/link"
import { useRouter } from "next/navigation"
import { useMutation, useQuery } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { ErrorBox, FieldError, Help, Loading, NativeSelect, Notice, PageHeader, StatusPill } from "@/components/common"
import { CardPicker } from "@/components/card-picker"
import { RequirePermission } from "@/components/require-permission"
import { keyRotationsAPI, profilesAPI, settingsAPI } from "@/lib/api"
import { CAMPAIGN_STATUS_LABEL, campaignTone, formatDateTime } from "@/lib/format"
import type { Card as SimCard, CampaignStatus } from "@/lib/types"

const hex2 = (n: number) => n.toString(16).toUpperCase().padStart(2, "0")

/** A key version entered as hex (e.g. 0A) or decimal; null when not 1 to 127. */
function kvnValue(v: string): number | null {
  const t = v.trim()
  const n = /^0x[0-9a-f]+$/i.test(t) ? parseInt(t, 16) : /^\d+$/.test(t) ? parseInt(t, 10) : NaN
  return n >= 1 && n <= 127 ? n : null
}

function NewRotation() {
  const router = useRouter()
  const profiles = useQuery({ queryKey: ["profiles", "all"], queryFn: () => profilesAPI.list() })
  const settings = useQuery({ queryKey: ["settings"], queryFn: settingsAPI.get, staleTime: 60_000 })
  const [profileId, setProfileId] = useState("")
  const [appId, setAppId] = useState("")
  const [toKvn, setToKvn] = useState("")
  const [newKeys, setNewKeys] = useState<"generated" | "imported">("generated")
  const [name, setName] = useState("")
  const [selected, setSelected] = useState<Map<string, SimCard>>(new Map())
  const [showProblems, setShowProblems] = useState(false)

  const profile = profiles.data?.data.find((p) => p.id === profileId)
  const app = profile?.applications.find((a) => a.id === appId)
  const fromKvn = app?.kic_keyset_id ?? null
  const to = kvnValue(toKvn)
  const problems = useMemo(
    () => ({
      app: app ? null : "Choose the application whose key set changes.",
      to: to === null ? "Enter a key version 1 to 127 (hex as 0x0A)." : to === fromKvn ? "The new key version must differ from the current one." : null,
      name: name.trim() ? null : "Give the rotation a name.",
      cards: selected.size > 0 ? null : "Choose at least one card.",
    }),
    [app, to, fromKvn, name, selected.size]
  )
  const create = useMutation({
    mutationFn: () =>
      keyRotationsAPI.create({
        name: name.trim(),
        application_id: appId,
        from_kvn: fromKvn!,
        to_kvn: to!,
        new_keys: newKeys,
        card_ids: Array.from(selected.keys()),
        send_window: settings.data?.default_send_window ?? null,
        start: false,
      }),
    onSuccess: (c) => router.push(`/campaigns/view/?id=${c.id}`),
  })
  const needsApproval = settings.data && settings.data.start_approval !== "off"

  if (profiles.isLoading) return <Loading />
  return (
    <Card>
      <CardHeader>
        <CardTitle>New key rotation</CardTitle>
        <CardDescription>
          Sends each card a PUT KEY that loads a new KIc, KID and KIK under a new key version. The keys are ciphered with the card&apos;s
          current KIK. A card counts as done when its answer carries the check values of the new keys; then they become its active keys.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <ErrorBox error={profiles.error} />
        <form
          className="space-y-5"
          onSubmit={(e) => {
            e.preventDefault()
            if (Object.values(problems).some(Boolean)) {
              setShowProblems(true)
              return
            }
            create.mutate()
          }}
        >
          <div className="grid gap-4 md:grid-cols-2">
            <div className="space-y-1.5">
              <Label htmlFor="rot-profile">Profile</Label>
              <NativeSelect
                id="rot-profile"
                value={profileId}
                onChange={(e) => {
                  setProfileId(e.target.value)
                  setAppId("")
                  setSelected(new Map())
                }}
              >
                <option value="">Choose a profile</option>
                {profiles.data?.data.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name}
                  </option>
                ))}
              </NativeSelect>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="rot-app">Application</Label>
              <NativeSelect
                id="rot-app"
                value={appId}
                disabled={!profile}
                onChange={(e) => {
                  setAppId(e.target.value)
                  const a = profile?.applications.find((x) => x.id === e.target.value)
                  if (a && !toKvn) setToKvn(String(a.kic_keyset_id + 1))
                }}
              >
                <option value="">Choose an application</option>
                {profile?.applications.map((a) => (
                  <option key={a.id} value={a.id}>
                    {a.name} (TAR {a.tar}, key set {hex2(a.kic_keyset_id)})
                  </option>
                ))}
              </NativeSelect>
              <FieldError message={showProblems ? problems.app : null} />
            </div>
          </div>
          {app && (app.por_mode !== "REPLY_ALWAYS" || !app.ciphered) && (
            <Notice>
              {app.name} {app.por_mode !== "REPLY_ALWAYS" ? `answers ${app.por_mode}` : "does not cipher its commands"}. A key rotation needs an
              application that ciphers and always answers, so the card can confirm the new keys.
            </Notice>
          )}
          <div className="grid gap-4 md:grid-cols-3">
            <div className="space-y-1.5">
              <Label>Current key version</Label>
              <p className="h-9 py-1.5 font-mono text-sm">{fromKvn === null ? "—" : `${hex2(fromKvn)} (${fromKvn})`}</p>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="rot-to">New key version</Label>
              <Input id="rot-to" className="w-32 font-mono" value={toKvn} onChange={(e) => setToKvn(e.target.value)} placeholder="e.g. 4" />
              <FieldError message={showProblems ? problems.to : null} />
            </div>
            <fieldset className="space-y-1.5">
              <legend className="text-sm font-medium">New keys</legend>
              <label className="flex items-center gap-2 text-sm">
                <input type="radio" name="rot-keys" checked={newKeys === "generated"} onChange={() => setNewKeys("generated")} />
                Generated by the engine
              </label>
              <label className="flex items-center gap-2 text-sm">
                <input type="radio" name="rot-keys" checked={newKeys === "imported"} onChange={() => setNewKeys("imported")} />
                Already imported as pending
              </label>
            </fieldset>
          </div>
          <Help>
            Generated keys are random, of the same type and length as the current ones, and stay in the key store. Imported keys come from a key
            import with status pending at the new key version.
          </Help>
          <div className="space-y-1.5">
            <Label>Cards</Label>
            {profile ? (
              <CardPicker profileId={profile.id} selected={selected} onChange={setSelected} />
            ) : (
              <p className="text-sm text-muted-foreground">Choose a profile first.</p>
            )}
            <FieldError message={showProblems ? problems.cards : null} />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="rot-name">Name</Label>
            <Input id="rot-name" className="max-w-md" value={name} onChange={(e) => setName(e.target.value)} placeholder="e.g. Key set 04 for batch 12" />
            <FieldError message={showProblems ? problems.name : null} />
          </div>
          <Help>
            The rotation is saved as a draft campaign with the default send window. Start it from the campaign page
            {needsApproval ? " once a second person has approved it" : ""}. When every card has confirmed, set the application&apos;s key set to
            the new version on the profile page.
          </Help>
          <Button type="submit" disabled={create.isPending}>
            Create key rotation
          </Button>
          <ErrorBox error={create.error} />
        </form>
      </CardContent>
    </Card>
  )
}

function Rotations() {
  const list = useQuery({ queryKey: ["key-rotations"], queryFn: keyRotationsAPI.list, refetchInterval: 5000 })
  if (list.isLoading) return <Loading />
  const rows = list.data?.data ?? []
  return (
    <Card>
      <CardHeader>
        <CardTitle>Key rotations</CardTitle>
      </CardHeader>
      <CardContent>
        <ErrorBox error={list.error} />
        {rows.length === 0 ? (
          <Notice>No key rotations yet.</Notice>
        ) : (
          <div className="rounded-md border">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Name</TableHead>
                  <TableHead>Change</TableHead>
                  <TableHead>Status</TableHead>
                  <TableHead>Cards confirmed</TableHead>
                  <TableHead>Created</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {rows.map((c) => (
                  <TableRow key={c.id}>
                    <TableCell>
                      <Link href={`/campaigns/view/?id=${c.id}`} className="text-primary hover:underline">
                        {c.name}
                      </Link>
                    </TableCell>
                    <TableCell className="text-xs">{c.summary}</TableCell>
                    <TableCell>
                      <StatusPill tone={campaignTone(c.status)}>{CAMPAIGN_STATUS_LABEL[c.status as CampaignStatus] ?? c.status}</StatusPill>
                      {c.approval_required && !c.approved_by && (
                        <StatusPill tone="warning" className="ml-2">
                          Needs approval
                        </StatusPill>
                      )}
                    </TableCell>
                    <TableCell className="tabular-nums">
                      {c.stats.completed} of {c.stats.total}
                      {c.stats.failed > 0 ? `, ${c.stats.failed} failed` : ""}
                    </TableCell>
                    <TableCell className="text-xs">
                      {formatDateTime(c.created_at)}
                      {c.created_by ? ` by ${c.created_by}` : ""}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
      </CardContent>
    </Card>
  )
}

export default function KeyRotationsPage() {
  return (
    <div className="max-w-5xl space-y-6">
      <PageHeader
        title="Key rotation"
        description="Change the SCP80 keys of cards over the air with PUT KEY. Only key custodians and admins create rotations; key values are never shown."
      />
      <RequirePermission need="keys">
        <NewRotation />
        <Rotations />
      </RequirePermission>
    </div>
  )
}
