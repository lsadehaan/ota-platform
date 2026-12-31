"use client"

import React, { useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { Download } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { ErrorBox, FieldError, Help, StatusPill } from "@/components/common"
import { SendWindowFields, type WindowForm, windowBody, windowForm, windowProblem, windowText } from "@/components/send-window"
import { campaignsAPI, download } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { formatDateTime } from "@/lib/format"
import type { Campaign } from "@/lib/types"

export const MAX_THROTTLE = 10000

/** The browser's time zone, e.g. "Europe/Lisbon". */
export function localZone(): string {
  return Intl.DateTimeFormat().resolvedOptions().timeZone
}

/** Problem with a throttle field value; empty means no throttle. */
export function throttleError(v: string): string | null {
  if (!v.trim()) return null
  return /^\d+$/.test(v.trim()) && +v >= 1 && +v <= MAX_THROTTLE ? null : `Enter 1 to ${MAX_THROTTLE}, or leave it empty.`
}

/** A datetime-local value for a time, in the browser's time zone. */
function localInput(iso: string): string {
  const d = new Date(iso)
  const pad = (n: number) => String(n).padStart(2, "0")
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`
}

export function ThrottleField({
  id,
  value,
  onChange,
  problem,
}: {
  id: string
  value: string
  onChange: (v: string) => void
  problem?: string | null
}) {
  return (
    <div className="space-y-1.5">
      <Label htmlFor={id}>Throttle (SMS per second)</Label>
      <Input
        id={id}
        inputMode="numeric"
        className="w-32"
        placeholder="none"
        value={value}
        onChange={(e) => onChange(e.target.value)}
        aria-describedby={`${id}-help`}
      />
      <Help id={`${id}-help`}>
        The most SMS per second this campaign sends. Cards over the rate wait their turn; none fails for it. Empty: as fast as the SMSC link
        takes them.
      </Help>
      <FieldError message={problem} />
    </div>
  )
}

/** The signed-in person's name as the engine records it (created_by, approved_by). */
function actorName(kind: string, name: string): string {
  return kind === "key" ? `key:${name}` : kind === "console" ? `console:${name}` : name
}

/** Send window of an existing campaign: when it may send, open or closed now, and its change form. */
function SendWindowSetting({ campaign, done }: { campaign: Campaign; done: () => void }) {
  const { can } = useAuth()
  const [form, setForm] = useState<WindowForm | null>(null)
  const save = useMutation({
    mutationFn: (f: WindowForm) => campaignsAPI.setSendWindow(campaign.id, windowBody(f)),
    onSuccess: () => {
      setForm(null)
      done()
    },
  })
  const s = campaign.status
  const open = can("operate") && (s === "draft" || s === "scheduled" || s === "running" || s === "paused")
  const w = campaign.send_window
  return (
    <div className="space-y-2 rounded-md border p-3">
      <div className="flex items-center justify-between gap-2">
        <div>
          <p className="text-xs text-muted-foreground">Send window</p>
          <p className="text-sm font-medium">
            {windowText(w)}
            {w && campaign.send_window_open !== null && (
              <StatusPill tone={campaign.send_window_open ? "success" : "warning"} className="ml-2">
                {campaign.send_window_open ? "Open" : "Closed"}
              </StatusPill>
            )}
          </p>
          {w && campaign.send_window_changes_at && (
            <p className="text-xs text-muted-foreground">
              {campaign.send_window_open ? "Closes" : "Opens"} {formatDateTime(campaign.send_window_changes_at)}
            </p>
          )}
        </div>
        {open && !form && (
          <Button variant="outline" size="sm" onClick={() => setForm(windowForm(w))}>
            Change
          </Button>
        )}
      </div>
      {form && (
        <form
          className="space-y-2"
          onSubmit={(e) => {
            e.preventDefault()
            if (!windowProblem(form)) save.mutate(form)
          }}
        >
          <SendWindowFields id="window-edit" value={form} onChange={setForm} showProblem />
          {s === "running" && <Help>A running campaign follows the new window within 2 seconds.</Help>}
          <div className="flex gap-2">
            <Button type="submit" size="sm" disabled={save.isPending || !!windowProblem(form)}>
              Save
            </Button>
            <Button type="button" variant="ghost" size="sm" onClick={() => setForm(null)}>
              Cancel
            </Button>
          </div>
        </form>
      )}
      <ErrorBox error={save.error} />
    </div>
  )
}

/** Second-person approval, when the engine asks for one before this campaign starts. */
function Approval({ campaign, done }: { campaign: Campaign; done: () => void }) {
  const { can, me } = useAuth()
  const approve = useMutation({ mutationFn: () => campaignsAPI.approve(campaign.id), onSuccess: done })
  if (!campaign.approval_required && !campaign.approved_by) return null
  const s = campaign.status
  const mine = !!me && actorName(me.kind, me.name).replace(/^console:/, "") === (campaign.created_by ?? "").replace(/^console:/, "")
  const canApprove = can("operate") && me?.kind !== "key" && !mine && !campaign.approved_by && (s === "draft" || s === "scheduled")
  return (
    <div className="space-y-2 rounded-md border p-3">
      <div className="flex items-center justify-between gap-2">
        <div>
          <p className="text-xs text-muted-foreground">Approval</p>
          {campaign.approved_by ? (
            <p className="text-sm font-medium">
              Approved by {campaign.approved_by}
              {campaign.approved_at ? ` ${formatDateTime(campaign.approved_at)}` : ""}
            </p>
          ) : (
            <p className="text-sm font-medium">
              <StatusPill tone="warning">Needs approval</StatusPill>
            </p>
          )}
        </div>
        {canApprove && (
          <Button
            size="sm"
            disabled={approve.isPending}
            onClick={() => {
              if (window.confirm(`Approve "${campaign.name}"? It can then be started${s === "scheduled" ? " and starts at its scheduled time" : ""}.`))
                approve.mutate()
            }}
          >
            Approve
          </Button>
        )}
      </div>
      {!campaign.approved_by && (
        <Help>
          {mine
            ? "A second person has to approve this campaign before it starts. You created it, so you cannot approve it."
            : me?.kind === "key"
              ? "A person who signed in has to approve this campaign; an API key cannot."
              : `The engine asks for a second person's approval before this campaign starts. ${campaign.created_by ? `It was created by ${campaign.created_by}.` : ""}`}
        </Help>
      )}
      <ErrorBox error={approve.error} />
    </div>
  )
}

/** Throttle, start time, send window and approval of an existing campaign, with their change forms. */
export function CampaignSettings({ campaign }: { campaign: Campaign }) {
  const { can } = useAuth()
  const qc = useQueryClient()
  const [editThrottle, setEditThrottle] = useState(false)
  const [throttle, setThrottle] = useState("")
  const [editStart, setEditStart] = useState(false)
  const [startAt, setStartAt] = useState("")
  const done = () => {
    qc.invalidateQueries({ queryKey: ["campaign", campaign.id] })
    setEditThrottle(false)
    setEditStart(false)
  }
  const saveThrottle = useMutation({
    mutationFn: () => campaignsAPI.setThrottle(campaign.id, throttle.trim() ? parseInt(throttle, 10) : null),
    onSuccess: done,
  })
  const saveStart = useMutation({
    mutationFn: (at: string | null) => campaignsAPI.setSchedule(campaign.id, at),
    onSuccess: done,
  })
  const s = campaign.status
  const throttleOpen = can("operate") && (s === "draft" || s === "scheduled" || s === "running" || s === "paused")
  const startOpen = can("operate") && (s === "draft" || s === "scheduled")
  const tProblem = throttleError(throttle)
  const sProblem = startAt && new Date(startAt).getTime() > Date.now() ? null : "Choose a time in the future."

  return (
    <div className="grid gap-4 md:grid-cols-2">
      <div className="space-y-2 rounded-md border p-3">
        <div className="flex items-center justify-between gap-2">
          <div>
            <p className="text-xs text-muted-foreground">Throttle</p>
            <p className="text-sm font-medium">
              {campaign.throttle_sms_per_sec ? `${campaign.throttle_sms_per_sec} SMS per second` : "None"}
            </p>
          </div>
          {throttleOpen && !editThrottle && (
            <Button
              variant="outline"
              size="sm"
              onClick={() => {
                setThrottle(campaign.throttle_sms_per_sec ? String(campaign.throttle_sms_per_sec) : "")
                setEditThrottle(true)
              }}
            >
              Change
            </Button>
          )}
        </div>
        {editThrottle && (
          <form
            className="space-y-2"
            onSubmit={(e) => {
              e.preventDefault()
              if (!tProblem) saveThrottle.mutate()
            }}
          >
            <ThrottleField id="throttle-edit" value={throttle} onChange={setThrottle} problem={tProblem} />
            {s === "running" && <Help>A running campaign takes the new rate within 2 seconds.</Help>}
            <div className="flex gap-2">
              <Button type="submit" size="sm" disabled={saveThrottle.isPending || !!tProblem}>
                Save
              </Button>
              <Button type="button" variant="ghost" size="sm" onClick={() => setEditThrottle(false)}>
                Cancel
              </Button>
            </div>
            <ErrorBox error={saveThrottle.error} />
          </form>
        )}
      </div>

      <div className="space-y-2 rounded-md border p-3">
        <div className="flex items-center justify-between gap-2">
          <div>
            <p className="text-xs text-muted-foreground">Start</p>
            <p className="text-sm font-medium">
              {s === "scheduled" && campaign.scheduled_at
                ? `Scheduled for ${formatDateTime(campaign.scheduled_at)}`
                : campaign.started_at
                  ? `Started ${formatDateTime(campaign.started_at)}`
                  : "Not scheduled"}
            </p>
          </div>
          {startOpen && !editStart && (
            <div className="flex gap-2">
              <Button
                variant="outline"
                size="sm"
                onClick={() => {
                  setStartAt(campaign.scheduled_at ? localInput(campaign.scheduled_at) : "")
                  setEditStart(true)
                }}
              >
                {s === "scheduled" ? "Move" : "Schedule"}
              </Button>
              {s === "scheduled" && (
                <Button
                  variant="outline"
                  size="sm"
                  disabled={saveStart.isPending}
                  onClick={() => {
                    if (window.confirm("Cancel the scheduled start? The campaign goes back to draft.")) saveStart.mutate(null)
                  }}
                >
                  Cancel schedule
                </Button>
              )}
            </div>
          )}
        </div>
        {editStart && (
          <form
            className="space-y-2"
            onSubmit={(e) => {
              e.preventDefault()
              if (!sProblem) saveStart.mutate(new Date(startAt).toISOString())
            }}
          >
            <Label htmlFor="start-edit">Start at</Label>
            <Input id="start-edit" type="datetime-local" className="w-64" value={startAt} onChange={(e) => setStartAt(e.target.value)} />
            <Help>Time in {localZone()}.</Help>
            <div className="flex gap-2">
              <Button type="submit" size="sm" disabled={saveStart.isPending || !!sProblem}>
                Save
              </Button>
              <Button type="button" variant="ghost" size="sm" onClick={() => setEditStart(false)}>
                Cancel
              </Button>
            </div>
          </form>
        )}
        <ErrorBox error={saveStart.error} />
      </div>
      <SendWindowSetting campaign={campaign} done={done} />
      <Approval campaign={campaign} done={done} />
    </div>
  )
}

/** Button that downloads the campaign's per-card results as CSV. */
export function ExportResults({ campaign }: { campaign: Campaign }) {
  const exp = useMutation({
    mutationFn: () => download(`/api/v1/campaigns/${campaign.id}/results.csv`, `campaign-${campaign.name}-results.csv`),
  })
  return (
    <>
      <Button variant="outline" size="sm" onClick={() => exp.mutate()} disabled={exp.isPending || campaign.status === "draft" || campaign.card_results_deleted}>
        <Download className="mr-2 h-4 w-4" /> Export CSV
      </Button>
      {exp.error && <ErrorBox error={exp.error} />}
    </>
  )
}
