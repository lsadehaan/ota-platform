"use client"

import React, { useState } from "react"
import Link from "next/link"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { DefinitionList, ErrorBox, FieldError, Help, Loading, Notice, PageHeader } from "@/components/common"
import { RequirePermission } from "@/components/require-permission"
import { SendWindowFields, type WindowForm, windowBody, windowForm, windowProblem, windowText } from "@/components/send-window"
import { ApiError, settingsAPI } from "@/lib/api"
import { formatDateTime } from "@/lib/format"
import type { EngineSettings, StartApproval } from "@/lib/types"

const APPROVAL: { value: StartApproval; label: string; help: string }[] = [
  { value: "off", label: "Off", help: "Anyone with the operator role starts campaigns." },
  {
    value: "key_changes",
    label: "Key changes",
    help: "Key rotations (PUT KEY over SMS and the SCP81 PSK rotation) need a second person's approval before they start.",
  },
  { value: "all", label: "All campaigns", help: "Every campaign needs a second person's approval before it starts." },
]

function EditableSettings({ s }: { s: EngineSettings }) {
  const qc = useQueryClient()
  const [approval, setApproval] = useState<StartApproval>(s.start_approval)
  const [win, setWin] = useState<WindowForm>(windowForm(s.default_send_window))
  const [retention, setRetention] = useState(String(s.message_retention_days))
  const [states, setStates] = useState(String(s.card_state_retention_days))
  const [saved, setSaved] = useState(false)
  const daysProblem = (v: string) => (/^\d+$/.test(v.trim()) && +v <= 3650 ? null : "Enter 0 (keep) to 3650 days.")
  const retentionProblem = daysProblem(retention)
  const statesProblem = daysProblem(states)
  const winProblem = windowProblem(win)
  const changes: Parameters<typeof settingsAPI.update>[0] = {}
  if (approval !== s.start_approval) changes.start_approval = approval
  if (windowText(windowBody(win)) !== windowText(s.default_send_window)) changes.default_send_window = windowBody(win)
  if (!retentionProblem && +retention !== s.message_retention_days) changes.message_retention_days = +retention
  if (!statesProblem && +states !== s.card_state_retention_days) changes.card_state_retention_days = +states
  const dirty = Object.keys(changes).length > 0
  const save = useMutation({
    mutationFn: (deleteResults: boolean) => settingsAPI.update(deleteResults ? { ...changes, delete_card_results: true } : changes),
    onSuccess: (v) => {
      qc.setQueryData(["settings"], v)
      setSaved(true)
    },
  })
  // The engine does not delete card results before someone has seen how many.
  const refused = save.error instanceof ApiError && save.error.status === 409 && typeof save.error.body.campaigns === "number" ? save.error : null
  const losing = Number(refused?.body.campaigns ?? 0)
  return (
    <Card>
      <CardHeader>
        <CardTitle>Rules</CardTitle>
        <CardDescription>
          Changes apply at once and are recorded in the audit trail.
          {s.updated_by && s.updated_at ? ` Last changed ${formatDateTime(s.updated_at)} by ${s.updated_by}.` : ""}
        </CardDescription>
      </CardHeader>
      <CardContent>
        <form
          className="space-y-6"
          onSubmit={(e) => {
            e.preventDefault()
            if (!retentionProblem && !statesProblem && !winProblem && dirty) save.mutate(false)
          }}
          onChange={() => setSaved(false)}
        >
          <fieldset className="space-y-2">
            <legend className="text-sm font-medium">Approval before start</legend>
            {APPROVAL.map((a) => (
              <label key={a.value} className="flex items-start gap-2 text-sm">
                <input type="radio" name="approval" className="mt-1" checked={approval === a.value} onChange={() => setApproval(a.value)} />
                <span>
                  {a.label}
                  <span className="block text-xs text-muted-foreground">{a.help}</span>
                </span>
              </label>
            ))}
            <Help>The approver is a named user other than the one who created the campaign. API keys cannot approve.</Help>
          </fieldset>

          <div className="space-y-1.5">
            <SendWindowFields id="default-window" value={win} onChange={setWin} showProblem />
            <Help>New campaigns start with this window. Each campaign can change it; existing campaigns keep theirs.</Help>
          </div>

          <div className="space-y-1.5">
            <Label htmlFor="retention">Message log kept for (days)</Label>
            <Input id="retention" inputMode="numeric" className="w-28" value={retention} onChange={(e) => setRetention(e.target.value)} />
            <Help>
              Counted from the day an SMS was sent; 0 keeps every SMS. SMS of a running or paused campaign are always kept. With fewer days than
              card results, a campaign shows the result of a card and no longer its SMS.
            </Help>
            <FieldError message={retentionProblem} />
          </div>

          <div className="space-y-1.5">
            <Label htmlFor="state-retention">Card results kept for (days)</Label>
            <Input id="state-retention" inputMode="numeric" className="w-28" value={states} onChange={(e) => setStates(e.target.value)} />
            <Help>
              Counted from the end of the campaign; 397 days are 13 months, 0 keeps every result. After that the campaign and its totals stay.
              Its card list, the export of its results and the retry of failed cards go. A running or paused campaign keeps its cards.
            </Help>
            <FieldError message={statesProblem} />
            {s.card_state_retention_from && Date.parse(s.card_state_retention_from) > Date.now() && (
              <Notice>
                An upgrade set this period. The first card results are deleted after {formatDateTime(s.card_state_retention_from)}. Change the
                period before then to keep them longer.
              </Notice>
            )}
            {s.card_states_deleted_before && (
              <Help>Deleted so far: the card results of campaigns that started before {formatDateTime(s.card_states_deleted_before)}.</Help>
            )}
          </div>

          <div className="flex items-center gap-3">
            <Button type="submit" disabled={!dirty || save.isPending || !!retentionProblem || !!statesProblem || !!winProblem}>
              Save
            </Button>
            {saved && !dirty && <span className="text-sm text-muted-foreground">Saved.</span>}
          </div>
          {!refused && <ErrorBox error={save.error} />}
        </form>
      </CardContent>
      <Dialog open={!!refused} onOpenChange={(open) => !open && !save.isPending && save.reset()}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>
              Delete the card results of {losing} campaign{losing === 1 ? "" : "s"}?
            </DialogTitle>
            <DialogDescription>
              With {+states} days the card results of {losing} ended campaign{losing === 1 ? "" : "s"} are deleted now. This cannot be undone.
            </DialogDescription>
          </DialogHeader>
          <p className="text-sm">
            The campaigns and their totals stay. Their card lists, result exports and the retry of failed cards go. Export the results first if
            you need them.
          </p>
          <DialogFooter>
            <Button variant="outline" disabled={save.isPending} onClick={() => save.reset()}>
              Cancel
            </Button>
            <Button variant="destructive" disabled={save.isPending} onClick={() => save.mutate(true)}>
              Delete and save
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </Card>
  )
}

// The campaign globe is off by default: it adds database load to every campaign.
function GlobeSwitch({ s }: { s: EngineSettings }) {
  const qc = useQueryClient()
  const [asking, setAsking] = useState(false)
  const change = useMutation({
    mutationFn: (on: boolean) => settingsAPI.update({ campaign_globe: on }),
    onSuccess: (v) => {
      qc.setQueryData(["settings"], v)
      setAsking(false)
    },
  })
  return (
    <Card>
      <CardHeader>
        <CardTitle>Campaign globe</CardTitle>
        <CardDescription>A map of where the SIMs of a campaign are and how each area is doing.</CardDescription>
      </CardHeader>
      <CardContent className="space-y-3">
        <p className="text-sm">
          The globe is <strong>{s.campaign_globe ? "on" : "off"}</strong>.
        </p>
        {s.campaign_globe ? (
          <>
            <Help>Turning it off removes its database load at once. The map is rebuilt when it is turned on again.</Help>
            <Button variant="outline" disabled={change.isPending} onClick={() => change.mutate(false)}>
              Turn off
            </Button>
          </>
        ) : (
          <Button variant="outline" onClick={() => setAsking(true)}>
            Turn on
          </Button>
        )}
        {!asking && <ErrorBox error={change.error} />}
      </CardContent>
      <Dialog open={asking} onOpenChange={(open) => !open && !change.isPending && setAsking(false)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Turn on the campaign globe?</DialogTitle>
            <DialogDescription>It adds database load and slows campaigns down.</DialogDescription>
          </DialogHeader>
          <div className="space-y-3 text-sm">
            <p>
              The globe records every card update and every delivery receipt a second time for the map. In the lab, campaigns sent 5 to 8 per
              cent fewer cards per second with the globe on.
            </p>
            <p>
              Turning it on rebuilds the map from the cards of all campaigns. With large campaigns this takes a while; the map fills in as it
              goes.
            </p>
          </div>
          <ErrorBox error={change.error} />
          <DialogFooter>
            <Button variant="outline" disabled={change.isPending} onClick={() => setAsking(false)}>
              Cancel
            </Button>
            <Button disabled={change.isPending} onClick={() => change.mutate(true)}>
              Turn on
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </Card>
  )
}

function Settings() {
  const q = useQuery({ queryKey: ["settings"], queryFn: settingsAPI.get })
  if (q.isLoading) return <Loading />
  if (q.error) return <ErrorBox error={q.error} />
  const s = q.data!
  return (
    <div className="space-y-6">
      <EditableSettings key={s.updated_at ?? "initial"} s={s} />
      <GlobeSwitch s={s} />
      <Card>
        <CardHeader>
          <CardTitle>SMSC link</CardTitle>
        </CardHeader>
        <CardContent className="space-y-2">
          <DefinitionList
            items={[["Rate cap for all campaigns", s.smsc_rate_cap_sms_per_sec ? `${s.smsc_rate_cap_sms_per_sec} SMS per second` : "None"]]}
          />
          <Help>
            Changed on the{" "}
            <Link href="/smsc/" className="text-primary hover:underline">
              SMSC link
            </Link>{" "}
            page.
          </Help>
        </CardContent>
      </Card>
      <Card>
        <CardHeader>
          <CardTitle>Engine</CardTitle>
          <CardDescription>
            From the engine&apos;s environment, read at start. Change them in the deployment and restart the engine. Passwords, keys and tokens
            are not shown.
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          <DefinitionList
            items={[
              ["Product name", s.product_name],
              ["Instance", s.instance || "—"],
              ["Version", `${s.version}${s.commit ? ` (${s.commit.slice(0, 12)})` : ""}`],
              ["Lab system", s.lab ? "Yes" : "No"],
              ["SIM view", s.sim_view_url || "—"],
              ["Attempts per card for new campaigns", String(s.default_max_attempts)],
            ]}
          />
          {s.environment.length > 0 && (
            <div className="max-h-96 overflow-auto rounded-md border">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Variable</TableHead>
                    <TableHead>Value</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {s.environment.map((e) => (
                    <TableRow key={e.name}>
                      <TableCell className="font-mono text-xs">{e.name}</TableCell>
                      <TableCell className="font-mono text-xs wrap-anywhere">{e.value}</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </div>
          )}
        </CardContent>
      </Card>
    </div>
  )
}

export default function SettingsPage() {
  return (
    <div className="max-w-5xl space-y-6">
      <PageHeader title="Settings" description="Rules for starting and sending campaigns, how long SMS and card results are kept, the campaign globe and the engine's configuration." />
      <RequirePermission need="admin">
        <Settings />
      </RequirePermission>
    </div>
  )
}
