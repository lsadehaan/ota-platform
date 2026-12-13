"use client"

import React, { useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { Download } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { ErrorBox, FieldError, Help } from "@/components/common"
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

/** Throttle and start time of an existing campaign, with their change forms. */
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
      <Button variant="outline" size="sm" onClick={() => exp.mutate()} disabled={exp.isPending || campaign.status === "draft"}>
        <Download className="mr-2 h-4 w-4" /> Export CSV
      </Button>
      {exp.error && <ErrorBox error={exp.error} />}
    </>
  )
}
