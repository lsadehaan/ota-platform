"use client"

import React, { useState } from "react"
import { X } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { FieldError, Help, NativeSelect } from "@/components/common"
import { formatPlmn, hexProblem, normalizeHex, plmnProblem } from "@/lib/format"
import type { EFInfo, TemplateParam } from "@/lib/types"

export type ParamValues = Record<string, unknown>

export function initialParamValues(params: TemplateParam[]): ParamValues {
  const v: ParamValues = {}
  for (const p of params) {
    if (p.default !== undefined && p.default !== null) {
      v[p.name] = p.type === "plmn_list" && Array.isArray(p.default) ? p.default : String(p.default)
    } else {
      v[p.name] = p.type === "plmn_list" ? [] : ""
    }
  }
  return v
}

/** Client-side problems per parameter (the engine checks again and answers 422). */
export function paramProblems(params: TemplateParam[], values: ParamValues): Record<string, string> {
  const out: Record<string, string> = {}
  for (const p of params) {
    const v = values[p.name]
    switch (p.type) {
      case "plmn_list": {
        const list = (v as string[]) ?? []
        if (p.required && list.length === 0) out[p.name] = "Add at least one network."
        break
      }
      case "int": {
        const s = String(v ?? "").trim()
        if (!s) {
          if (p.required) out[p.name] = "Enter a number."
        } else if (!/^\d+$/.test(s)) out[p.name] = "Enter a whole number."
        break
      }
      case "hex": {
        const s = String(v ?? "")
        if (!s.trim()) {
          if (p.required) out[p.name] = "Enter hex bytes."
        } else {
          const e = hexProblem(s, { label: "Data" })
          if (e) out[p.name] = e
        }
        break
      }
      case "fid": {
        const s = normalizeHex(String(v ?? ""))
        if (!s) {
          if (p.required) out[p.name] = "Choose or enter a file ID."
        } else if (!/^[0-9a-f]{4}$/.test(s)) out[p.name] = "A file ID is 4 hex digits, e.g. 6f7b."
        break
      }
      default: {
        const s = String(v ?? "")
        if (p.required && !s.trim()) out[p.name] = "Required."
      }
    }
  }
  return out
}

/** Values as the engine expects them; empty optional values are left out. */
export function paramPayload(params: TemplateParam[], values: ParamValues): ParamValues {
  const out: ParamValues = {}
  for (const p of params) {
    const v = values[p.name]
    switch (p.type) {
      case "plmn_list":
        out[p.name] = v ?? []
        break
      case "int": {
        const s = String(v ?? "").trim()
        if (s) out[p.name] = parseInt(s, 10)
        break
      }
      case "hex":
      case "fid": {
        const s = normalizeHex(String(v ?? ""))
        if (s) out[p.name] = s
        break
      }
      default: {
        const s = String(v ?? "")
        if (s !== "") out[p.name] = s
      }
    }
  }
  return out
}

function PlmnChips({
  id,
  value,
  onChange,
  describedBy,
}: {
  id: string
  value: string[]
  onChange: (v: string[]) => void
  describedBy?: string
}) {
  const [draft, setDraft] = useState("")
  const [error, setError] = useState<string | null>(null)

  function add() {
    const v = draft.replace(/[\s-]/g, "")
    if (!v) return
    const e = plmnProblem(v)
    if (e) {
      setError(e)
      return
    }
    if (value.includes(v)) {
      setError(`${formatPlmn(v)} is already in the list.`)
      return
    }
    onChange([...value, v])
    setDraft("")
    setError(null)
  }

  return (
    <div className="space-y-2">
      {value.length > 0 && (
        <ul className="flex flex-wrap gap-2" aria-label="Networks added">
          {value.map((p) => (
            <li key={p} className="flex items-center gap-1 rounded-full border bg-muted px-3 py-1 font-mono text-sm">
              {formatPlmn(p)}
              <button
                type="button"
                className="rounded-full p-0.5 hover:bg-background"
                onClick={() => onChange(value.filter((x) => x !== p))}
                aria-label={`Remove ${formatPlmn(p)}`}
              >
                <X className="h-3 w-3" />
              </button>
            </li>
          ))}
        </ul>
      )}
      <div className="flex gap-2">
        <Input
          id={id}
          value={draft}
          inputMode="numeric"
          placeholder="MCC+MNC, e.g. 00102"
          onChange={(e) => {
            setDraft(e.target.value)
            setError(null)
          }}
          onKeyDown={(e) => {
            if (e.key === "Enter" || e.key === ",") {
              e.preventDefault()
              add()
            }
          }}
          aria-describedby={describedBy}
          className="max-w-xs font-mono"
        />
        <Button type="button" variant="outline" onClick={add}>
          Add
        </Button>
      </div>
      <FieldError message={error} />
    </div>
  )
}

function FidPicker({
  id,
  value,
  files,
  onChange,
  describedBy,
}: {
  id: string
  value: string
  files: EFInfo[]
  onChange: (v: string) => void
  describedBy?: string
}) {
  const norm = normalizeHex(value)
  const known = files.find((f) => f.fid.toLowerCase() === norm)
  return (
    <div className="space-y-2">
      <div className="flex flex-wrap gap-2">
        <NativeSelect
          aria-label="Known files"
          className="max-w-sm"
          value={known ? known.fid : ""}
          onChange={(e) => onChange(e.target.value)}
        >
          <option value="">Other (enter the FID)</option>
          {files.map((f) => (
            <option key={`${f.df}/${f.fid}`} value={f.fid}>
              {f.name} ({f.fid}) — {f.df}
            </option>
          ))}
        </NativeSelect>
        <Input
          id={id}
          value={value}
          onChange={(e) => onChange(e.target.value)}
          placeholder="6f7b"
          maxLength={4}
          className="w-28 font-mono"
          aria-describedby={describedBy}
        />
      </div>
      {known && (
        <p className="text-xs text-muted-foreground">
          {known.description ? `${known.description} · ` : ""}
          {known.structure}, {known.size} bytes
        </p>
      )}
    </div>
  )
}

export function TemplateParamsForm({
  params,
  values,
  onChange,
  files,
  problems,
  showProblems,
}: {
  params: TemplateParam[]
  values: ParamValues
  onChange: (v: ParamValues) => void
  files: EFInfo[]
  problems: Record<string, string>
  showProblems: boolean
}) {
  const set = (name: string, v: unknown) => onChange({ ...values, [name]: v })
  return (
    <div className="space-y-5">
      {params.map((p) => {
        const id = `param-${p.name}`
        const helpId = `${id}-help`
        const problem = showProblems ? problems[p.name] : undefined
        return (
          <div key={p.name} className="space-y-1.5">
            <Label htmlFor={id}>
              {p.label || p.name}
              {!p.required && <span className="ml-1 font-normal text-muted-foreground">(optional)</span>}
            </Label>
            {p.type === "plmn_list" ? (
              <PlmnChips id={id} value={(values[p.name] as string[]) ?? []} onChange={(v) => set(p.name, v)} describedBy={helpId} />
            ) : p.type === "fid" ? (
              <FidPicker id={id} value={String(values[p.name] ?? "")} files={files} onChange={(v) => set(p.name, v)} describedBy={helpId} />
            ) : p.type === "int" ? (
              <Input
                id={id}
                inputMode="numeric"
                className="w-40"
                value={String(values[p.name] ?? "")}
                onChange={(e) => set(p.name, e.target.value)}
                aria-describedby={helpId}
                aria-invalid={problem ? true : undefined}
              />
            ) : p.type === "hex" ? (
              <textarea
                id={id}
                rows={3}
                spellCheck={false}
                className="flex w-full rounded-md border border-input bg-background px-3 py-2 font-mono text-sm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
                value={String(values[p.name] ?? "")}
                onChange={(e) => set(p.name, e.target.value)}
                aria-describedby={helpId}
                aria-invalid={problem ? true : undefined}
              />
            ) : (
              <Input
                id={id}
                className="max-w-md"
                value={String(values[p.name] ?? "")}
                onChange={(e) => set(p.name, e.target.value)}
                aria-describedby={helpId}
                aria-invalid={problem ? true : undefined}
              />
            )}
            {p.help && <Help id={helpId}>{p.help}</Help>}
            <FieldError message={problem} />
          </div>
        )
      })}
    </div>
  )
}
