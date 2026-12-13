"use client"

import React from "react"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { FieldError, Help } from "@/components/common"
import { cn } from "@/lib/utils"
import type { SendWindow } from "@/lib/types"

/** Form state of a send window; off: the campaign sends at any time. */
export interface WindowForm {
  on: boolean
  start: string
  end: string
  timeZone: string
  days: number[]
}

const DAY_NAMES = ["Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"]
const TIME = /^([01]\d|2[0-3]):[0-5]\d$/

/** The browser's time zone, e.g. "Europe/Lisbon". */
function browserZone(): string {
  return Intl.DateTimeFormat().resolvedOptions().timeZone
}

/** The form for a stored window (or the default one); none: off, 08:00 to 20:00 in the browser's zone. */
export function windowForm(w: SendWindow | null | undefined, on = !!w): WindowForm {
  if (!w) return { on, start: "08:00", end: "20:00", timeZone: browserZone(), days: [] }
  return { on, start: w.start, end: w.end, timeZone: w.time_zone, days: w.days ?? [] }
}

/** What is wrong with the form; null when it can be sent. */
export function windowProblem(f: WindowForm): string | null {
  if (!f.on) return null
  if (!TIME.test(f.start) || !TIME.test(f.end)) return "Enter the times as HH:MM, e.g. 08:00."
  if (f.start === f.end) return "Start and end are the same. Switch the window off to send at any time."
  if (!f.timeZone.trim()) return "Enter a time zone, e.g. Europe/Lisbon or UTC."
  return null
}

/** The window to send to the engine; null when off. */
export function windowBody(f: WindowForm): SendWindow | null {
  if (!f.on) return null
  const w: SendWindow = { start: f.start, end: f.end, time_zone: f.timeZone.trim() }
  if (f.days.length > 0 && f.days.length < 7) w.days = [...f.days].sort()
  return w
}

/** "08:00 to 20:00 Europe/Lisbon, Mon Tue Wed" or "Any time". */
export function windowText(w: SendWindow | null | undefined): string {
  if (!w) return "Any time"
  const days = w.days && w.days.length > 0 ? `, ${w.days.map((d) => DAY_NAMES[d - 1]).join(" ")}` : ""
  const overnight = w.end < w.start ? " (overnight)" : ""
  return `${w.start} to ${w.end}${overnight} ${w.time_zone}${days}`
}

export function SendWindowFields({
  id,
  value,
  onChange,
  showProblem,
}: {
  id: string
  value: WindowForm
  onChange: (v: WindowForm) => void
  showProblem?: boolean
}) {
  const set = (patch: Partial<WindowForm>) => onChange({ ...value, ...patch })
  const problem = windowProblem(value)
  return (
    <fieldset className="space-y-2">
      <legend className="text-sm font-medium">Send window</legend>
      <label className="flex items-center gap-2 text-sm">
        <input type="checkbox" checked={value.on} onChange={(e) => set({ on: e.target.checked })} />
        Send only at set hours
      </label>
      {value.on && (
        <div className="space-y-3 rounded-md border p-3">
          <div className="flex flex-wrap items-end gap-3">
            <div className="space-y-1.5">
              <Label htmlFor={`${id}-start`}>From</Label>
              <Input id={`${id}-start`} type="time" className="w-28" value={value.start} onChange={(e) => set({ start: e.target.value })} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor={`${id}-end`}>To</Label>
              <Input id={`${id}-end`} type="time" className="w-28" value={value.end} onChange={(e) => set({ end: e.target.value })} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor={`${id}-zone`}>Time zone</Label>
              <Input
                id={`${id}-zone`}
                className="w-52"
                value={value.timeZone}
                onChange={(e) => set({ timeZone: e.target.value })}
                placeholder="Europe/Lisbon"
              />
            </div>
          </div>
          <div className="flex flex-wrap gap-1.5" role="group" aria-label="Days">
            {DAY_NAMES.map((name, i) => {
              const d = i + 1
              const on = value.days.includes(d)
              return (
                <button
                  key={d}
                  type="button"
                  aria-pressed={on}
                  onClick={() => set({ days: on ? value.days.filter((x) => x !== d) : [...value.days, d] })}
                  className={cn(
                    "rounded-md border px-2.5 py-1 text-xs",
                    on ? "border-line2 bg-accent text-info" : "text-muted-foreground hover:bg-well"
                  )}
                >
                  {name}
                </button>
              )
            })}
          </div>
          <Help>
            Cards wait outside these hours; none fails for it. No day picked means every day. An end before the start runs over midnight. The
            time zone is an IANA name such as Europe/Lisbon, America/Sao_Paulo or UTC.
          </Help>
          <FieldError message={showProblem ? problem : null} />
        </div>
      )}
    </fieldset>
  )
}
