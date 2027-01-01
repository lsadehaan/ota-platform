"use client"

import React, { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Progress } from "@/components/ui/progress"
import { DefinitionList, ErrorBox, FieldError, Help, Loading, PageHeader, StatusPill } from "@/components/common"
import { smscAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { formatDateTime } from "@/lib/format"
import type { SMSCLink } from "@/lib/types"

const STATE = {
  bound: { label: "Bound", tone: "success" },
  partly_bound: { label: "Partly bound", tone: "warning" },
  not_bound: { label: "Not bound", tone: "danger" },
} as const

function Sending({ link }: { link: SMSCLink }) {
  const { can } = useAuth()
  const qc = useQueryClient()
  const [reason, setReason] = useState("")
  const sw = useMutation({
    mutationFn: (sending: boolean) => smscAPI.setSending(sending, reason.trim()),
    onSuccess: (v) => {
      qc.setQueryData(["smsc-link"], v)
      setReason("")
    },
  })
  return (
    <Card>
      <CardHeader>
        <CardTitle>Sending</CardTitle>
        <CardDescription>
          Off holds the new SMS of every campaign: cards wait, none fails for it. The bind stays up, so receipts and answers of SMS already sent
          still come in.
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        <div className="flex items-center gap-3">
          <StatusPill tone={link.sending ? "success" : "warning"}>{link.sending ? "On" : "Off"}</StatusPill>
          {link.changed_at && (
            <span className="text-sm text-muted-foreground">
              Switched {link.sending ? "on" : "off"} {formatDateTime(link.changed_at)}
              {link.changed_by ? ` by ${link.changed_by}` : ""}
              {link.reason ? `: ${link.reason}` : ""}
            </span>
          )}
        </div>
        {can("operate") && (
          <form
            className="flex flex-wrap items-end gap-3"
            onSubmit={(e) => {
              e.preventDefault()
              if (!link.sending || window.confirm("Switch sending off? All campaigns stop sending until it is switched on again.")) {
                sw.mutate(!link.sending)
              }
            }}
          >
            <div className="w-80 space-y-1.5">
              <Label htmlFor="link-reason">Reason</Label>
              <Input id="link-reason" value={reason} maxLength={200} onChange={(e) => setReason(e.target.value)} placeholder="e.g. SMSC maintenance" />
            </div>
            <Button type="submit" variant={link.sending ? "destructive" : "default"} disabled={sw.isPending}>
              {link.sending ? "Switch sending off" : "Switch sending on"}
            </Button>
          </form>
        )}
        <ErrorBox error={sw.error} />
      </CardContent>
    </Card>
  )
}

function RateCap({ link }: { link: SMSCLink }) {
  const { can } = useAuth()
  const qc = useQueryClient()
  const [edit, setEdit] = useState(false)
  const [value, setValue] = useState("")
  const save = useMutation({
    mutationFn: () => smscAPI.setRateCap(value.trim() ? parseInt(value, 10) : null),
    onSuccess: (v) => {
      qc.setQueryData(["smsc-link"], v)
      setEdit(false)
    },
  })
  const problem = !value.trim() || (/^\d+$/.test(value.trim()) && +value >= 1 && +value <= 100000) ? null : "Enter 1 to 100000, or leave it empty."
  return (
    <Card>
      <CardHeader>
        <CardTitle>Rate cap</CardTitle>
        <CardDescription>
          The most SMS per second all campaigns together send on this link. A campaign&apos;s own throttle still applies under it. Cards over the
          rate wait; none fails for it.
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-3">
        <div className="flex items-center justify-between gap-3">
          <p className="text-sm font-medium">{link.rate_cap_sms_per_sec ? `${link.rate_cap_sms_per_sec} SMS per second` : "No cap"}</p>
          {can("admin") && !edit && (
            <Button
              variant="outline"
              size="sm"
              onClick={() => {
                setValue(link.rate_cap_sms_per_sec ? String(link.rate_cap_sms_per_sec) : "")
                setEdit(true)
              }}
            >
              Change
            </Button>
          )}
        </div>
        {edit && (
          <form
            className="flex flex-wrap items-end gap-3"
            onSubmit={(e) => {
              e.preventDefault()
              if (!problem) save.mutate()
            }}
          >
            <div className="space-y-1.5">
              <Label htmlFor="rate-cap">SMS per second</Label>
              <Input id="rate-cap" inputMode="numeric" className="w-32" placeholder="none" value={value} onChange={(e) => setValue(e.target.value)} />
            </div>
            <Button type="submit" size="sm" disabled={!!problem || save.isPending}>
              Save
            </Button>
            <Button type="button" variant="ghost" size="sm" onClick={() => setEdit(false)}>
              Cancel
            </Button>
          </form>
        )}
        <FieldError message={edit ? problem : null} />
        <Help>Each engine applies the cap to its own sending. Only admins change it; the change is in the audit trail.</Help>
        <ErrorBox error={save.error} />
      </CardContent>
    </Card>
  )
}

const LIMIT = {
  "": "",
  window: ", held back by the SMPP window",
  rate: ", held back by a throttle or the rate cap",
  smsc_load: ", held back because the SMSC is full",
  no_load_signal: ", held back: the SMSC does not report its load. Set a rate cap.",
}

export default function SMSCLinkPage() {
  const link = useQuery({ queryKey: ["smsc-link"], queryFn: smscAPI.link, refetchInterval: 3000 })
  if (link.isLoading) return <Loading />
  if (link.error) return <ErrorBox error={link.error} />
  const l = link.data!
  const st = STATE[l.state]
  const use = l.window_capacity ? Math.round((100 * l.window_in_use) / l.window_capacity) : 0
  return (
    <div className="max-w-5xl space-y-6">
      <PageHeader title="SMSC link" description="The engine's SMPP bind to the SMSC, and the switch that holds sending." />
      <div className="grid gap-6 lg:grid-cols-2">
        <Card>
          <CardHeader>
            <CardTitle className="flex items-center gap-3">
              Bind <StatusPill tone={st.tone}>{st.label}</StatusPill>
            </CardTitle>
          </CardHeader>
          <CardContent className="space-y-4">
            <div className="space-y-1.5">
              <div className="flex justify-between text-sm">
                <span>Window in use</span>
                <span className="tabular-nums">
                  {l.window_in_use} of {l.window_capacity}
                </span>
              </div>
              <Progress value={use} className="h-2" aria-label="SMPP window in use" />
              <Help>SMS parts sent and not yet answered by the SMSC. A full window means the SMSC is the limit.</Help>
            </div>
            <DefinitionList
              items={[
                ["Connections", `${l.active_connections} of ${l.connections} bound`],
                ["Waiting at the engine", `${l.queue_depth.toLocaleString()} SMS${LIMIT[l.limited_by]}`],
                ["SMSC", <span key="h" className="font-mono text-xs">{`${l.host}:${l.port}${l.tls ? " (TLS)" : ""}`}</span>],
                ["System ID", <span key="s" className="font-mono text-xs">{l.system_id}</span>],
                ["Source address", l.source_addr || "—"],
                ["Window per connection", String(l.window_size)],
              ]}
            />
            <Help>The bind is set in the engine&apos;s settings (SMPP_*); it cannot be changed here.</Help>
          </CardContent>
        </Card>
        <Sending link={l} />
        <RateCap link={l} />
      </div>
    </div>
  )
}
