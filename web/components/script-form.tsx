"use client"

import React, { useState } from "react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { ErrorBox, FieldError, Help } from "@/components/common"
import { hexProblem } from "@/lib/format"

export interface ScriptValues {
  name: string
  description: string
  target_tar: string
  commands: string
}

export function scriptProblems(v: ScriptValues): Record<string, string> {
  const e: Record<string, string> = {}
  if (!v.name.trim()) e.name = "Give the script a name."
  if (!/^[0-9a-fA-F]{6}$/.test(v.target_tar.trim())) e.target_tar = "A TAR is 6 hex digits, e.g. b00010."
  const lines = v.commands.split("\n").map((l) => l.trim()).filter(Boolean)
  if (lines.length === 0) e.commands = "Enter at least one command."
  for (let i = 0; i < lines.length; i++) {
    const p = hexProblem(lines[i], { label: `Line ${i + 1}` })
    if (p) {
      e.commands = p
      break
    }
  }
  return e
}

export function ScriptForm({
  initial,
  readOnly,
  submitLabel,
  pending,
  error,
  onSubmit,
}: {
  initial: ScriptValues
  readOnly?: boolean
  submitLabel: string
  pending?: boolean
  error?: unknown
  onSubmit: (v: ScriptValues) => void
}) {
  const [v, setV] = useState(initial)
  const [tried, setTried] = useState(false)
  const errors = scriptProblems(v)
  const show = (k: string) => (tried ? errors[k] : null)
  return (
    <form
      className="space-y-4"
      onSubmit={(e) => {
        e.preventDefault()
        setTried(true)
        if (Object.keys(errors).length === 0) onSubmit({ ...v, target_tar: v.target_tar.trim().toLowerCase() })
      }}
    >
      <div className="grid gap-4 md:grid-cols-2">
        <div className="space-y-1.5">
          <Label htmlFor="s-name">Name</Label>
          <Input id="s-name" value={v.name} readOnly={readOnly} onChange={(e) => setV({ ...v, name: e.target.value })} />
          <FieldError message={show("name")} />
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="s-tar">TAR</Label>
          <Input
            id="s-tar"
            className="w-32 font-mono"
            maxLength={6}
            value={v.target_tar}
            readOnly={readOnly}
            onChange={(e) => setV({ ...v, target_tar: e.target.value })}
          />
          <Help>Which application on the SIM the script is meant for.</Help>
          <FieldError message={show("target_tar")} />
        </div>
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="s-desc">Description (optional)</Label>
        <Input id="s-desc" value={v.description} readOnly={readOnly} onChange={(e) => setV({ ...v, description: e.target.value })} />
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="s-cmds">Commands</Label>
        <textarea
          id="s-cmds"
          rows={10}
          spellCheck={false}
          readOnly={readOnly}
          value={v.commands}
          onChange={(e) => setV({ ...v, commands: e.target.value })}
          className="flex w-full rounded-md border border-input bg-background px-3 py-2 font-mono text-sm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          placeholder={"00a4000c027f10\n00b0000004"}
        />
        <Help>One APDU per line, in hex. A raw-command campaign can load this script.</Help>
        <FieldError message={show("commands")} />
      </div>
      <ErrorBox error={error} />
      {!readOnly && (
        <Button type="submit" disabled={pending}>
          {submitLabel}
        </Button>
      )}
    </form>
  )
}
