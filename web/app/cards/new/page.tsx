"use client"

import React, { useEffect, useState } from "react"
import { useRouter } from "next/navigation"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { BackLink, DefinitionList, ErrorBox, FieldError, Help, Loading, Notice, PageHeader, Steps } from "@/components/common"
import { applicationSummary } from "@/components/profile-forms"
import { RequirePermission } from "@/components/require-permission"
import { ApiError, cardsAPI, profilesAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { hexProblem, iccidProblem, imsiProblem, keyLengths, msisdnProblem, normalizeHex } from "@/lib/format"
import { cn } from "@/lib/utils"
import type { Preset, Profile } from "@/lib/types"

const STEPS = ["Card numbers", "Profile", "Keys", "Review"]

function digits(v: string) {
  return v.replace(/[\s-]/g, "")
}

/** Allowed key lengths for a profile: the union over its applications. */
function profileKeyLengths(p: Profile | undefined, which: "kic" | "kid"): number[] {
  const apps = p?.applications ?? []
  if (apps.length === 0) return [8, 16, 24, 32]
  const set = new Set<number>()
  for (const a of apps) keyLengths(which === "kic" ? a.kic_algo : a.kid_algo).forEach((n) => set.add(n))
  return Array.from(set).sort((x, y) => x - y)
}

function ProfileChoice({ profile, active, onChoose }: { profile: Profile; active: boolean; onChoose: () => void }) {
  return (
    <button
      type="button"
      role="radio"
      aria-checked={active}
      onClick={onChoose}
      className={cn(
        "w-full rounded-lg border p-4 text-left transition-colors focus-visible:outline-hidden focus-visible:ring-2 focus-visible:ring-ring",
        active ? "border-primary ring-1 ring-primary" : "hover:bg-muted/50"
      )}
    >
      <div className="flex items-center justify-between">
        <span className="font-medium">{profile.name}</span>
        <span className="text-xs text-muted-foreground">
          {profile.card_count} card{profile.card_count === 1 ? "" : "s"}
        </span>
      </div>
      {profile.applications.length === 0 ? (
        <p className="mt-1 text-sm text-warn">No applications: a campaign cannot reach a card with this profile yet.</p>
      ) : (
        <ul className="mt-2 space-y-1 text-sm">
          {profile.applications.map((a) => (
            <li key={a.id}>
              {a.name} <code className="font-mono text-xs">TAR {a.tar}</code>
              <span className="block text-xs text-muted-foreground">{applicationSummary(a)}</span>
            </li>
          ))}
        </ul>
      )}
    </button>
  )
}

function PresetRow({
  preset,
  existing,
  onUse,
}: {
  preset: Preset
  existing: Profile | undefined
  onUse: (profileId: string) => void
}) {
  const qc = useQueryClient()
  const create = useMutation({
    mutationFn: () => profilesAPI.create({ ...preset.profile, applications: [preset.application] }),
    onSuccess: (p) => {
      qc.invalidateQueries({ queryKey: ["profiles"] })
      onUse(p.id)
    },
  })
  return (
    <div className="space-y-2 rounded-md border p-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <p className="font-medium">{preset.name}</p>
          <p className="text-sm text-muted-foreground">{preset.description}</p>
          <p className="mt-1 text-xs text-muted-foreground">
            Profile &quot;{preset.profile.name}&quot; with {preset.application.name} (TAR {preset.application.tar}):{" "}
            {applicationSummary(preset.application)}
          </p>
        </div>
        {existing ? (
          <Button variant="outline" size="sm" onClick={() => onUse(existing.id)}>
            Use the existing profile
          </Button>
        ) : (
          <Button size="sm" onClick={() => create.mutate()} disabled={create.isPending}>
            Create profile and use it
          </Button>
        )}
      </div>
      <ErrorBox error={create.error} />
    </div>
  )
}

function RegisterCard() {
  const router = useRouter()
  const { can } = useAuth()
  const [step, setStep] = useState(1)
  const [iccid, setIccid] = useState("")
  const [imsi, setImsi] = useState("")
  const [msisdn, setMsisdn] = useState("")
  const [profileId, setProfileId] = useState("")
  const [kic, setKic] = useState("")
  const [kid, setKid] = useState("")
  const [kek, setKek] = useState("")
  const [kvn, setKvn] = useState("1")
  const [tried, setTried] = useState(false)

  const profiles = useQuery({ queryKey: ["profiles", "all"], queryFn: () => profilesAPI.list() })
  const presets = useQuery({ queryKey: ["presets"], queryFn: profilesAPI.presets, staleTime: 60_000 })
  const profile = profiles.data?.data.find((p) => p.id === profileId)

  // With a single profile there is nothing to choose.
  useEffect(() => {
    const list = profiles.data?.data ?? []
    if (!profileId && list.length === 1) setProfileId(list[0].id)
  }, [profiles.data, profileId])

  const kicLens = profileKeyLengths(profile, "kic")
  const kidLens = profileKeyLengths(profile, "kid")

  // Card keys are written by key custodians and admins; operators register the
  // card and a key custodian loads its keys (Key imports).
  const withKeys = can("keys")
  const problems: Record<number, Record<string, string | null>> = {
    1: { iccid: iccidProblem(digits(iccid)), imsi: imsiProblem(digits(imsi)), msisdn: msisdnProblem(digits(msisdn)) },
    2: { profile: profileId ? null : "Choose a profile." },
    3: !withKeys ? {} : {
      kic: hexProblem(kic, { exactBytes: kicLens, label: "KIc" }),
      kid: hexProblem(kid, { exactBytes: kidLens, label: "KID" }),
      kek: kek.trim() ? hexProblem(kek, { exactBytes: [16, 24, 32], label: "KEK" }) : null,
      kvn: /^\d+$/.test(kvn.trim()) && Number(kvn) >= 1 && Number(kvn) <= 15 ? null : "Enter a key set 1 to 15.",
    },
  }
  const stepOk = (n: number) => Object.values(problems[n] ?? {}).every((v) => !v)
  const show = (n: number, k: string) => (tried && step === n ? problems[n][k] : null)

  const create = useMutation({
    mutationFn: () =>
      cardsAPI.create({
        iccid: digits(iccid),
        imsi: digits(imsi),
        msisdn: digits(msisdn),
        profile_id: profileId,
        ...(withKeys ? { kvn: Number(kvn), kic: normalizeHex(kic), kid: normalizeHex(kid) } : {}),
        ...(withKeys && kek.trim() ? { kek: normalizeHex(kek) } : {}),
      }),
    onSuccess: (c) => router.push(`/cards/view/?id=${c.id}`),
    onError: (err) => {
      if (err instanceof ApiError && err.status === 409) setStep(1)
    },
  })

  function next() {
    setTried(true)
    if (!stepOk(step)) return
    setTried(false)
    setStep(step + 1)
  }

  const presetList = presets.data ?? []
  const profileList = profiles.data?.data ?? []

  return (
    <div className="max-w-3xl">
      <PageHeader back={<BackLink href="/cards/">Cards</BackLink>} title="Register a card" description="Tell the engine about a SIM card so campaigns can reach it." />
      <Steps steps={STEPS} current={step} />
      {create.error && <ErrorBox className="mb-4" error={create.error} />}

      {step === 1 && (
        <Card>
          <CardHeader>
            <CardTitle>Card numbers</CardTitle>
            <CardDescription>Printed on the card or its carrier, or read with a card reader.</CardDescription>
          </CardHeader>
          <CardContent className="space-y-4">
            <div className="space-y-1.5">
              <Label htmlFor="iccid">ICCID</Label>
              <Input id="iccid" inputMode="numeric" className="max-w-sm font-mono" value={iccid} onChange={(e) => setIccid(e.target.value)} aria-describedby="iccid-help" aria-invalid={show(1, "iccid") ? true : undefined} />
              <Help id="iccid-help">The card&apos;s serial number, 18 to 20 digits.</Help>
              <FieldError message={show(1, "iccid")} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="imsi">IMSI</Label>
              <Input id="imsi" inputMode="numeric" className="max-w-sm font-mono" value={imsi} onChange={(e) => setImsi(e.target.value)} aria-describedby="imsi-help" aria-invalid={show(1, "imsi") ? true : undefined} />
              <Help id="imsi-help">The subscriber identity on the network, 15 digits.</Help>
              <FieldError message={show(1, "imsi")} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="msisdn">MSISDN</Label>
              <Input id="msisdn" inputMode="numeric" className="max-w-sm font-mono" value={msisdn} onChange={(e) => setMsisdn(e.target.value)} aria-describedby="msisdn-help" aria-invalid={show(1, "msisdn") ? true : undefined} />
              <Help id="msisdn-help">The card&apos;s phone number in international form, digits only. The SMS go here.</Help>
              <FieldError message={show(1, "msisdn")} />
            </div>
          </CardContent>
        </Card>
      )}

      {step === 2 && (
        <div className="space-y-6">
          <Card>
            <CardHeader>
              <CardTitle>Profile</CardTitle>
              <CardDescription>The card type: its applications (TARs) and their security settings.</CardDescription>
            </CardHeader>
            <CardContent className="space-y-3">
              {profiles.isLoading ? (
                <Loading />
              ) : profileList.length === 0 ? (
                <Notice>No profiles yet.{can("admin") ? " Create one from a preset below." : " An administrator can create one."}</Notice>
              ) : (
                <div role="radiogroup" aria-label="Profiles" className="grid gap-3">
                  {profileList.map((p) => (
                    <ProfileChoice key={p.id} profile={p} active={p.id === profileId} onChoose={() => setProfileId(p.id)} />
                  ))}
                </div>
              )}
              <FieldError message={show(2, "profile")} />
            </CardContent>
          </Card>
          {presetList.some((p) => !profileList.find((x) => x.name === p.profile.name)) && (
            <Card>
              <CardHeader>
                <CardTitle>No suitable profile?</CardTitle>
                <CardDescription>
                  {can("admin")
                    ? "Ready-made settings for known cards. One click creates the profile with its application."
                    : "Ready-made settings exist, but creating a profile needs an admin key."}
                </CardDescription>
              </CardHeader>
              {can("admin") && (
                <CardContent className="space-y-3">
                  {presetList.map((p) => (
                    <PresetRow
                      key={p.id}
                      preset={p}
                      existing={profileList.find((x) => x.name === p.profile.name)}
                      onUse={(id) => setProfileId(id)}
                    />
                  ))}
                </CardContent>
              )}
            </Card>
          )}
        </div>
      )}

      {step === 3 && !withKeys && (
        <Card>
          <CardHeader>
            <CardTitle>Keys</CardTitle>
            <CardDescription>
              A key custodian or admin loads this card&apos;s keys, from the card vendor&apos;s file on the Key imports page. Until then campaigns cannot reach the card.
            </CardDescription>
          </CardHeader>
        </Card>
      )}

      {step === 3 && withKeys && (
        <Card>
          <CardHeader>
            <CardTitle>Keys</CardTitle>
            <CardDescription>
              The card&apos;s OTA keys, in hex. The engine stores them and never shows them again.
            </CardDescription>
          </CardHeader>
          <CardContent className="space-y-4">
            <div className="space-y-1.5">
              <Label htmlFor="kvn">Key set</Label>
              <Input id="kvn" inputMode="numeric" className="w-24 font-mono" value={kvn} onChange={(e) => setKvn(e.target.value)} aria-describedby="kvn-help" aria-invalid={show(3, "kvn") ? true : undefined} />
              <Help id="kvn-help">The key set (KVN 1 to 15) the card holds these keys in. Every OTA message to the card uses it.</Help>
              <FieldError message={show(3, "kvn")} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="kic">KIc</Label>
              <Input id="kic" autoComplete="off" spellCheck={false} className="font-mono" value={kic} onChange={(e) => setKic(e.target.value)} aria-describedby="kic-help" aria-invalid={show(3, "kic") ? true : undefined} />
              <Help id="kic-help">
                Encrypts the commands. {kicLens.join(", ")} bytes ({kicLens.map((n) => n * 2).join(", ")} hex digits) for this profile.
              </Help>
              <FieldError message={show(3, "kic")} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="kid">KID</Label>
              <Input id="kid" autoComplete="off" spellCheck={false} className="font-mono" value={kid} onChange={(e) => setKid(e.target.value)} aria-describedby="kid-help" aria-invalid={show(3, "kid") ? true : undefined} />
              <Help id="kid-help">
                Signs the commands (the checksum the card verifies). {kidLens.join(", ")} bytes for this profile.
              </Help>
              <FieldError message={show(3, "kid")} />
            </div>
            <details className="text-sm">
              <summary className="cursor-pointer text-muted-foreground">More: key encryption key (optional)</summary>
              <div className="mt-3 space-y-1.5">
                <Label htmlFor="kek">KEK</Label>
                <Input id="kek" autoComplete="off" spellCheck={false} className="font-mono" value={kek} onChange={(e) => setKek(e.target.value)} />
                <Help>Only needed to change keys on the card later. Leave empty if unknown.</Help>
                <FieldError message={show(3, "kek")} />
              </div>
            </details>
          </CardContent>
        </Card>
      )}

      {step === 4 && (
        <Card>
          <CardHeader>
            <CardTitle>Review</CardTitle>
          </CardHeader>
          <CardContent>
            <DefinitionList
              items={[
                ["ICCID", <span key="i" className="font-mono">{digits(iccid)}</span>],
                ["IMSI", <span key="m" className="font-mono">{digits(imsi)}</span>],
                ["MSISDN", <span key="s" className="font-mono">{digits(msisdn)}</span>],
                ["Profile", profile?.name ?? "—"],
                ["Applications", profile?.applications.map((a) => `${a.name} (TAR ${a.tar})`).join(", ") || "—"],
                ["Key set", withKeys ? kvn : "1"],
                ["KIc", withKeys ? `${normalizeHex(kic).length / 2} bytes` : "loaded later"],
                ["KID", withKeys ? `${normalizeHex(kid).length / 2} bytes` : "loaded later"],
                ["KEK", withKeys && kek.trim() ? `${normalizeHex(kek).length / 2} bytes` : "none"],
              ]}
            />
          </CardContent>
        </Card>
      )}

      <div className="mt-6 flex gap-2">
        {step > 1 && (
          <Button variant="outline" onClick={() => setStep(step - 1)}>
            Back
          </Button>
        )}
        {step < 4 ? (
          <Button onClick={next}>Next</Button>
        ) : (
          <Button onClick={() => create.mutate()} disabled={create.isPending}>
            {create.isPending ? "Registering" : "Register card"}
          </Button>
        )}
      </div>
    </div>
  )
}

export default function RegisterCardPage() {
  return (
    <RequirePermission need="operate">
      <RegisterCard />
    </RequirePermission>
  )
}
