"use client"

import React from "react"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Help, NativeSelect } from "@/components/common"
import {
  ALGOS,
  CERT_MODES,
  COUNTER_MODES,
  KIC_MODES,
  KID_MODES,
  POR_MODES,
  POR_PROTOCOLS,
  type ApplicationFields,
  type ProfileFields,
} from "@/lib/types"

export const DEFAULT_PROFILE: ProfileFields = { name: "", pid: 127, dcs: 246, buffer_size: 180, max_concat_sms: 7 }

export const DEFAULT_APPLICATION: ApplicationFields = {
  name: "",
  tar: "",
  kic_algo: "DES",
  kic_mode: "TRIPLE_DES_CBC_2_KEYS",
  kic_keyset_id: 1,
  kid_algo: "DES",
  kid_mode: "TRIPLE_DES_CBC_2_KEYS",
  kid_keyset_id: 1,
  certification_mode: "CC",
  ciphered: true,
  counter_mode: "COUNTER_MUST_BE_HIGHER",
  por_mode: "REPLY_ALWAYS",
  por_protocol: "SMS_SUBMIT",
  por_ciphered: false,
  por_cert_mode: "CC",
}

const LABELS: Record<string, string> = {
  NO_SECURITY: "None",
  RC: "RC (redundancy check)",
  CC: "CC (cryptographic checksum)",
  NO_COUNTER: "No counter",
  COUNTER_NO_REPLAY: "Counter, no check",
  COUNTER_MUST_BE_HIGHER: "Counter must be higher",
  COUNTER_MUST_BE_ONE_HIGHER: "Counter must be exactly one higher",
  NO_REPLY: "No PoR",
  REPLY_ALWAYS: "Always",
  REPLY_ON_ERROR: "Only on error",
  SMS_DELIVER_REPORT: "In the delivery report",
  SMS_SUBMIT: "As a separate SMS from the card",
  DES_CBC: "DES CBC",
  TRIPLE_DES_CBC_2_KEYS: "3DES CBC, 2 keys",
  TRIPLE_DES_CBC_3_KEYS: "3DES CBC, 3 keys",
  AES_CBC: "AES CBC",
  AES_CMAC: "AES CMAC",
}

export const enumLabel = (v: string) => LABELS[v] ?? v

export function profileProblems(p: ProfileFields): Record<string, string> {
  const e: Record<string, string> = {}
  if (!p.name.trim()) e.name = "Give the profile a name."
  const int = (k: keyof ProfileFields, lo: number, hi: number) => {
    const v = Number(p[k])
    if (!Number.isInteger(v) || v < lo || v > hi) e[k] = `Enter ${lo} to ${hi}.`
  }
  int("pid", 0, 255)
  int("dcs", 0, 255)
  int("buffer_size", 1, 65535)
  int("max_concat_sms", 1, 255)
  return e
}

export function applicationProblems(a: ApplicationFields): Record<string, string> {
  const e: Record<string, string> = {}
  if (!a.name.trim()) e.name = "Give the application a name."
  if (!/^[0-9a-fA-F]{6}$/.test(a.tar.replace(/\s/g, ""))) e.tar = "A TAR is 6 hex digits, e.g. b00010."
  for (const k of ["kic_keyset_id", "kid_keyset_id"] as const) {
    const v = Number(a[k])
    if (!Number.isInteger(v) || v < 1 || v > 15) e[k] = "Enter 1 to 15."
  }
  if (a.kic_algo === "AES" && a.kic_mode !== "AES_CBC") e.kic_mode = "With AES, KIc mode is AES CBC."
  if (a.kic_algo === "DES" && a.kic_mode === "AES_CBC") e.kic_mode = "AES CBC needs the AES algorithm."
  if (a.kid_algo === "AES" && a.kid_mode !== "AES_CMAC") e.kid_mode = "With AES, KID mode is AES CMAC."
  if (a.kid_algo === "DES" && a.kid_mode === "AES_CMAC") e.kid_mode = "AES CMAC needs the AES algorithm."
  return e
}

function Field({
  id,
  label,
  help,
  error,
  children,
}: {
  id: string
  label: string
  help?: string
  error?: string
  children: React.ReactNode
}) {
  return (
    <div className="space-y-1.5">
      <Label htmlFor={id}>{label}</Label>
      {children}
      {help && <Help>{help}</Help>}
      {error && <p className="text-xs text-destructive">{error}</p>}
    </div>
  )
}

export function ProfileFieldsForm({
  value,
  onChange,
  errors,
  idPrefix = "profile",
}: {
  value: ProfileFields
  onChange: (v: ProfileFields) => void
  errors: Record<string, string>
  idPrefix?: string
}) {
  const num = (k: keyof ProfileFields) => (e: React.ChangeEvent<HTMLInputElement>) =>
    onChange({ ...value, [k]: e.target.value === "" ? ("" as unknown as number) : Number(e.target.value) })
  return (
    <div className="grid gap-4 md:grid-cols-2">
      <Field id={`${idPrefix}-name`} label="Name" error={errors.name}>
        <Input id={`${idPrefix}-name`} value={value.name} onChange={(e) => onChange({ ...value, name: e.target.value })} />
      </Field>
      <div />
      <Field id={`${idPrefix}-pid`} label="Protocol identifier (PID)" help="TP-PID of the SMS, usually 127 (SIM data download)." error={errors.pid}>
        <Input id={`${idPrefix}-pid`} inputMode="numeric" value={String(value.pid)} onChange={num("pid")} />
      </Field>
      <Field id={`${idPrefix}-dcs`} label="Data coding scheme (DCS)" help="TP-DCS of the SMS, usually 246 (8-bit, class 2)." error={errors.dcs}>
        <Input id={`${idPrefix}-dcs`} inputMode="numeric" value={String(value.dcs)} onChange={num("dcs")} />
      </Field>
      <Field id={`${idPrefix}-buf`} label="Buffer size (bytes)" help="Largest command packet the card accepts." error={errors.buffer_size}>
        <Input id={`${idPrefix}-buf`} inputMode="numeric" value={String(value.buffer_size)} onChange={num("buffer_size")} />
      </Field>
      <Field id={`${idPrefix}-concat`} label="Most SMS per message" help="Longer packets are split over this many concatenated SMS." error={errors.max_concat_sms}>
        <Input id={`${idPrefix}-concat`} inputMode="numeric" value={String(value.max_concat_sms)} onChange={num("max_concat_sms")} />
      </Field>
    </div>
  )
}

function EnumSelect<T extends string>({
  id,
  value,
  options,
  onChange,
}: {
  id: string
  value: T
  options: readonly T[]
  onChange: (v: T) => void
}) {
  return (
    <NativeSelect id={id} value={value} onChange={(e) => onChange(e.target.value as T)}>
      {options.map((o) => (
        <option key={o} value={o}>
          {enumLabel(o)}
        </option>
      ))}
    </NativeSelect>
  )
}

export function ApplicationFieldsForm({
  value,
  onChange,
  errors,
  idPrefix = "app",
}: {
  value: ApplicationFields
  onChange: (v: ApplicationFields) => void
  errors: Record<string, string>
  idPrefix?: string
}) {
  const set = <K extends keyof ApplicationFields>(k: K, v: ApplicationFields[K]) => onChange({ ...value, [k]: v })
  const id = (s: string) => `${idPrefix}-${s}`
  return (
    <div className="space-y-6">
      <div className="grid gap-4 md:grid-cols-2">
        <Field id={id("name")} label="Name" error={errors.name}>
          <Input id={id("name")} value={value.name} onChange={(e) => set("name", e.target.value)} placeholder="e.g. USIM RFM" />
        </Field>
        <Field id={id("tar")} label="TAR" help="Which application on the SIM receives the command. 6 hex digits." error={errors.tar}>
          <Input id={id("tar")} className="font-mono" value={value.tar} maxLength={6} onChange={(e) => set("tar", e.target.value)} placeholder="b00010" />
        </Field>
      </div>

      <fieldset className="space-y-3">
        <legend className="text-sm font-semibold">Encryption (KIc)</legend>
        <div className="grid gap-4 md:grid-cols-3">
          <Field id={id("kic-algo")} label="Algorithm">
            <EnumSelect
              id={id("kic-algo")}
              value={value.kic_algo}
              options={ALGOS}
              onChange={(v) => onChange({ ...value, kic_algo: v, kic_mode: v === "AES" ? "AES_CBC" : "TRIPLE_DES_CBC_2_KEYS" })}
            />
          </Field>
          <Field id={id("kic-mode")} label="Mode" error={errors.kic_mode}>
            <EnumSelect id={id("kic-mode")} value={value.kic_mode} options={KIC_MODES} onChange={(v) => set("kic_mode", v)} />
          </Field>
          <Field id={id("kic-ks")} label="Key set (1–15)" error={errors.kic_keyset_id}>
            <Input id={id("kic-ks")} inputMode="numeric" value={String(value.kic_keyset_id)} onChange={(e) => set("kic_keyset_id", Number(e.target.value))} />
          </Field>
        </div>
        <label className="flex items-center gap-2 text-sm">
          <input type="checkbox" className="h-4 w-4" checked={value.ciphered} onChange={(e) => set("ciphered", e.target.checked)} />
          Encrypt the commands sent to the card
        </label>
      </fieldset>

      <fieldset className="space-y-3">
        <legend className="text-sm font-semibold">Integrity (KID)</legend>
        <div className="grid gap-4 md:grid-cols-3">
          <Field id={id("kid-algo")} label="Algorithm">
            <EnumSelect
              id={id("kid-algo")}
              value={value.kid_algo}
              options={ALGOS}
              onChange={(v) => onChange({ ...value, kid_algo: v, kid_mode: v === "AES" ? "AES_CMAC" : "TRIPLE_DES_CBC_2_KEYS" })}
            />
          </Field>
          <Field id={id("kid-mode")} label="Mode" error={errors.kid_mode}>
            <EnumSelect id={id("kid-mode")} value={value.kid_mode} options={KID_MODES} onChange={(v) => set("kid_mode", v)} />
          </Field>
          <Field id={id("kid-ks")} label="Key set (1–15)" error={errors.kid_keyset_id}>
            <Input id={id("kid-ks")} inputMode="numeric" value={String(value.kid_keyset_id)} onChange={(e) => set("kid_keyset_id", Number(e.target.value))} />
          </Field>
        </div>
        <div className="grid gap-4 md:grid-cols-2">
          <Field id={id("cert")} label="Check on commands" help="How the card checks that a command is genuine.">
            <EnumSelect id={id("cert")} value={value.certification_mode} options={CERT_MODES} onChange={(v) => set("certification_mode", v)} />
          </Field>
          <Field id={id("counter")} label="Counter" help="Replay protection: each command carries a counter the card checks.">
            <EnumSelect id={id("counter")} value={value.counter_mode} options={COUNTER_MODES} onChange={(v) => set("counter_mode", v)} />
          </Field>
        </div>
      </fieldset>

      <fieldset className="space-y-3">
        <legend className="text-sm font-semibold">Proof of Receipt (PoR)</legend>
        <p className="text-xs text-muted-foreground">The PoR is the card&apos;s answer saying whether it ran the commands.</p>
        <div className="grid gap-4 md:grid-cols-3">
          <Field id={id("por-mode")} label="When">
            <EnumSelect id={id("por-mode")} value={value.por_mode} options={POR_MODES} onChange={(v) => set("por_mode", v)} />
          </Field>
          <Field id={id("por-proto")} label="How it comes back">
            <EnumSelect id={id("por-proto")} value={value.por_protocol} options={POR_PROTOCOLS} onChange={(v) => set("por_protocol", v)} />
          </Field>
          <Field id={id("por-cert")} label="Check on the PoR">
            <EnumSelect id={id("por-cert")} value={value.por_cert_mode} options={CERT_MODES} onChange={(v) => set("por_cert_mode", v)} />
          </Field>
        </div>
        <label className="flex items-center gap-2 text-sm">
          <input type="checkbox" className="h-4 w-4" checked={value.por_ciphered} onChange={(e) => set("por_ciphered", e.target.checked)} />
          The card encrypts the PoR
        </label>
      </fieldset>
    </div>
  )
}

/** Compact summary of an application's settings. */
export function applicationSummary(a: ApplicationFields): string {
  const sec = a.certification_mode === "NO_SECURITY" ? "no checksum" : a.certification_mode
  return `${a.ciphered ? enumLabel(a.kic_mode) : "not encrypted"}, ${sec}, ${enumLabel(a.counter_mode).toLowerCase()}, PoR ${enumLabel(a.por_mode).toLowerCase()}`
}

export function normalizeApplication(a: ApplicationFields): ApplicationFields {
  return { ...a, name: a.name.trim(), tar: a.tar.replace(/\s/g, "").toLowerCase(), kic_keyset_id: Number(a.kic_keyset_id), kid_keyset_id: Number(a.kid_keyset_id) }
}
