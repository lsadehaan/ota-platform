"use client"

import React, { Suspense, useState } from "react"
import Link from "next/link"
import { useRouter, useSearchParams } from "next/navigation"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Cpu, Trash2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { BackLink, DefinitionList, ErrorBox, FieldError, Help, Loading, NativeSelect, Notice, PageHeader, Pager, StatusPill } from "@/components/common"
import { CardKeys, CardSCP81 } from "@/components/card-keys-scp81"
import { MessagesTable } from "@/components/messages-table"
import { cardsAPI, profilesAPI, type CardWrite } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { useConfig } from "@/lib/config"
import { formatDateTime, hexProblem, msisdnProblem, normalizeHex } from "@/lib/format"
import { simViewAPI } from "@/lib/simview"
import type { Card as SimCard } from "@/lib/types"

function EditCard({ card }: { card: SimCard }) {
  const qc = useQueryClient()
  const { can } = useAuth()
  const withKeys = can("keys")
  const profiles = useQuery({ queryKey: ["profiles", "all"], queryFn: () => profilesAPI.list() })
  const [msisdn, setMsisdn] = useState(card.msisdn)
  const [status, setStatus] = useState(card.status)
  const [profileId, setProfileId] = useState(card.profile_id)
  const [kic, setKic] = useState("")
  const [kid, setKid] = useState("")
  const [tried, setTried] = useState(false)
  const [saved, setSaved] = useState(false)

  const problems = {
    msisdn: msisdnProblem(msisdn),
    kic: kic.trim() ? hexProblem(kic, { exactBytes: [8, 16, 24, 32], label: "KIc" }) : null,
    kid: kid.trim() ? hexProblem(kid, { exactBytes: [8, 16, 24, 32], label: "KID" }) : null,
  }
  const save = useMutation({
    mutationFn: () => {
      const body: CardWrite = {}
      if (msisdn !== card.msisdn) body.msisdn = msisdn
      if (status !== card.status) body.status = status
      if (profileId !== card.profile_id) body.profile_id = profileId
      if (kic.trim()) body.kic = normalizeHex(kic)
      if (kid.trim()) body.kid = normalizeHex(kid)
      return cardsAPI.update(card.id, body)
    },
    onSuccess: () => {
      setSaved(true)
      setKic("")
      setKid("")
      qc.invalidateQueries({ queryKey: ["card", card.id] })
    },
  })

  return (
    <form
      className="space-y-4"
      onSubmit={(e) => {
        e.preventDefault()
        setTried(true)
        setSaved(false)
        if (Object.values(problems).every((p) => !p)) save.mutate()
      }}
    >
      <div className="grid gap-4 md:grid-cols-3">
        <div className="space-y-1.5">
          <Label htmlFor="msisdn">MSISDN</Label>
          <Input id="msisdn" className="font-mono" value={msisdn} onChange={(e) => setMsisdn(e.target.value)} />
          <FieldError message={tried ? problems.msisdn : null} />
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="status">Status</Label>
          <NativeSelect id="status" value={status} onChange={(e) => setStatus(e.target.value)}>
            <option value="active">active</option>
            <option value="inactive">inactive</option>
            <option value="blocked">blocked</option>
          </NativeSelect>
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="profile">Profile</Label>
          <NativeSelect id="profile" value={profileId} onChange={(e) => setProfileId(e.target.value)}>
            {profiles.data?.data.map((p) => (
              <option key={p.id} value={p.id}>
                {p.name}
              </option>
            )) ?? <option value={card.profile_id}>{card.profile_name}</option>}
          </NativeSelect>
        </div>
      </div>
      {withKeys && (
      <div className="grid gap-4 md:grid-cols-2">
        <div className="space-y-1.5">
          <Label htmlFor="kic">New KIc</Label>
          <Input id="kic" autoComplete="off" spellCheck={false} className="font-mono" value={kic} onChange={(e) => setKic(e.target.value)} />
          <FieldError message={tried ? problems.kic : null} />
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="kid">New KID</Label>
          <Input id="kid" autoComplete="off" spellCheck={false} className="font-mono" value={kid} onChange={(e) => setKid(e.target.value)} />
          <FieldError message={tried ? problems.kid : null} />
        </div>
      </div>
      )}
      <Help>
        {withKeys
          ? "Leave the key fields empty to keep the stored keys. Keys are never shown."
          : "Keys are changed by a key custodian or admin."}
      </Help>
      <ErrorBox error={save.error} />
      <div className="flex items-center gap-3">
        <Button type="submit" disabled={save.isPending}>
          Save changes
        </Button>
        {saved && <span className="text-sm text-muted-foreground">Saved.</span>}
      </div>
    </form>
  )
}

function CardView({ id }: { id: string }) {
  const router = useRouter()
  const { can } = useAuth()
  const config = useConfig()
  const [page, setPage] = useState(1)
  const card = useQuery({ queryKey: ["card", id], queryFn: () => cardsAPI.get(id), refetchInterval: 5000 })
  const counters = useQuery({ queryKey: ["card", id, "counters"], queryFn: () => cardsAPI.counters(id), refetchInterval: 5000 })
  const messages = useQuery({
    queryKey: ["card", id, "messages", page],
    queryFn: () => cardsAPI.messages(id, { page, page_size: 20 }),
    refetchInterval: 5000,
  })
  const sims = useQuery({
    queryKey: ["simview", "cards", config.simViewBase],
    queryFn: () => simViewAPI.cards(config.simViewBase),
    enabled: !!config.simViewBase,
    staleTime: 60_000,
    retry: false,
  })
  const del = useMutation({ mutationFn: () => cardsAPI.delete(id), onSuccess: () => router.push("/cards/") })

  if (card.isLoading) return <Loading />
  if (card.error) return <ErrorBox error={card.error} />
  const c = card.data!
  const sim = sims.data?.find((s) => s.iccid === c.iccid)

  return (
    <div className="max-w-5xl space-y-6">
      <PageHeader
        back={<BackLink href="/cards/">Cards</BackLink>}
        title={<span className="font-mono">{c.iccid}</span>}
        description={`MSISDN ${c.msisdn} · profile ${c.profile_name}`}
        actions={
          <>
            {sim && (
              <Button variant="outline" asChild>
                <Link href={`/sim/?card=${encodeURIComponent(sim.id)}`}>
                  <Cpu className="mr-2 h-4 w-4" /> Watch the SIM
                </Link>
              </Button>
            )}
            {can("operate") && (
              <Button
                variant="outline"
                disabled={del.isPending}
                onClick={() => {
                  if (window.confirm(`Delete the card ${c.iccid}? Its keys are deleted too.`)) del.mutate()
                }}
              >
                <Trash2 className="mr-2 h-4 w-4" /> Delete
              </Button>
            )}
          </>
        }
      />
      <ErrorBox error={del.error} />
      <Card>
        <CardContent className="pt-6">
          <DefinitionList
            items={[
              ["ICCID", <span key="i" className="font-mono">{c.iccid}</span>],
              ["IMSI", <span key="m" className="font-mono">{c.imsi}</span>],
              ["MSISDN", <span key="s" className="font-mono">{c.msisdn}</span>],
              [
                "Profile",
                <Link key="p" href={`/profiles/view/?id=${c.profile_id}`} className="text-primary hover:underline">
                  {c.profile_name}
                </Link>,
              ],
              ["Status", c.status],
              [
                "Now",
                c.busy_campaign_id ? (
                  <Link key="b" href={`/campaigns/view/?id=${c.busy_campaign_id}`}>
                    <StatusPill tone="info">in a campaign</StatusPill>
                  </Link>
                ) : (
                  "idle"
                ),
              ],
              ["Registered", formatDateTime(c.created_at)],
            ]}
          />
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle className="text-base">Counters</CardTitle>
          <CardDescription>
            Each application keeps a counter the card checks so old commands cannot be replayed. The engine sends the next value.
          </CardDescription>
        </CardHeader>
        <CardContent>
          <ErrorBox error={counters.error} />
          {(counters.data?.length ?? 0) === 0 ? (
            <Notice>No counters yet: nothing has been sent to this card.</Notice>
          ) : (
            <div className="rounded-md border">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Application</TableHead>
                    <TableHead>TAR</TableHead>
                    <TableHead>Counter</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {counters.data!.map((k) => (
                    <TableRow key={k.application_id}>
                      <TableCell>{k.application_name}</TableCell>
                      <TableCell className="font-mono text-xs">{k.tar}</TableCell>
                      <TableCell className="tabular-nums">{k.counter}</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </div>
          )}
        </CardContent>
      </Card>

      <CardKeys id={c.id} />
      <CardSCP81 id={c.id} />

      <Card>
        <CardHeader>
          <CardTitle className="text-base">Messages</CardTitle>
          <CardDescription>Newest first. Select one for the packet and the decoded PoR.</CardDescription>
        </CardHeader>
        <CardContent className="space-y-3">
          <ErrorBox error={messages.error} />
          <MessagesTable messages={messages.data?.data ?? []} loading={messages.isLoading} showCard={false} />
          {messages.data && (
            <Pager page={messages.data.page} totalPages={messages.data.total_pages} total={messages.data.total} onChange={setPage} />
          )}
        </CardContent>
      </Card>

      {can("operate") && (
        <Card>
          <CardHeader>
            <CardTitle className="text-base">Change</CardTitle>
          </CardHeader>
          <CardContent>
            <EditCard key={c.id} card={c} />
          </CardContent>
        </Card>
      )}
    </div>
  )
}

function Inner() {
  const id = useSearchParams().get("id")
  if (!id) return <Notice>No card chosen.</Notice>
  return <CardView id={id} />
}

export default function CardViewPage() {
  return (
    <Suspense fallback={<Loading />}>
      <Inner />
    </Suspense>
  )
}
