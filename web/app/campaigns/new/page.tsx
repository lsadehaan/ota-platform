"use client"

import React, { useEffect, useMemo, useState } from "react"
import { useRouter } from "next/navigation"
import { useMutation, useQuery } from "@tanstack/react-query"
import { Plus, Trash2, Wrench } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import {
  BackLink,
  DefinitionList,
  ErrorBox,
  FieldError,
  Help,
  Hex,
  Loading,
  NativeSelect,
  Notice,
  PageHeader,
  StatusPill,
  Steps,
} from "@/components/common"
import { CardPicker } from "@/components/card-picker"
import { RequirePermission } from "@/components/require-permission"
import { ThrottleField, localZone, throttleError } from "@/components/campaign-settings"
import { SendWindowFields, type WindowForm, windowBody, windowForm, windowProblem } from "@/components/send-window"
import {
  initialParamValues,
  paramPayload,
  paramProblems,
  TemplateParamsForm,
  type ParamValues,
} from "@/components/template-form"
import { campaignsAPI, errorText, profilesAPI, scriptsAPI, settingsAPI, templatesAPI } from "@/lib/api"
import { hexProblem, normalizeHex } from "@/lib/format"
import { cn } from "@/lib/utils"
import type { Application, Card as SimCard, CreateCampaignBody, Profile, Template, TemplateBuild } from "@/lib/types"

type Mode = "template" | "raw"

interface RawCommand {
  key: number
  application_id: string
  script: string
  expect_response: boolean
}

interface AppOption {
  app: Application
  profile: Profile
}

const RAW_ID = "__raw__"

function isUsimRfmTar(tar: string) {
  const n = parseInt(tar, 16)
  return n >= 0xb00010 && n <= 0xb0001f
}

function appLabel(o: AppOption) {
  return `${o.profile.name} · ${o.app.name} (TAR ${o.app.tar})`
}

// ---------- Step 1: template

function TemplateStep({
  templates,
  chosen,
  onChoose,
}: {
  templates: Template[]
  chosen: string | null
  onChoose: (id: string) => void
}) {
  return (
    <div className="space-y-4">
      <p className="text-sm text-muted-foreground">
        A template builds the commands for you. RFM (remote file management) templates change or read files on the SIM.
      </p>
      <div className="grid gap-3 md:grid-cols-2" role="radiogroup" aria-label="Templates">
        {templates.map((t) => {
          const disabled = !t.available
          const active = chosen === t.id
          return (
            <button
              key={t.id}
              type="button"
              role="radio"
              aria-checked={active}
              aria-disabled={disabled}
              disabled={disabled}
              onClick={() => onChoose(t.id)}
              className={cn(
                "rounded-lg border p-4 text-left transition-colors focus-visible:outline-hidden focus-visible:ring-2 focus-visible:ring-ring",
                active ? "border-primary ring-1 ring-primary" : "hover:bg-muted/50",
                disabled && "cursor-not-allowed opacity-50 hover:bg-transparent"
              )}
            >
              <div className="flex items-center justify-between gap-2">
                <span className="font-medium">{t.name || t.id}</span>
                <span className="text-xs uppercase text-muted-foreground">{t.category}</span>
              </div>
              <p className="mt-1 text-sm text-muted-foreground">{t.description}</p>
              {disabled && <p className="mt-2 text-xs font-medium">Planned — not available yet</p>}
            </button>
          )
        })}
        <button
          type="button"
          role="radio"
          aria-checked={chosen === RAW_ID}
          onClick={() => onChoose(RAW_ID)}
          className={cn(
            "rounded-lg border border-dashed p-4 text-left transition-colors focus-visible:outline-hidden focus-visible:ring-2 focus-visible:ring-ring",
            chosen === RAW_ID ? "border-primary ring-1 ring-primary" : "hover:bg-muted/50"
          )}
        >
          <div className="flex items-center gap-2 font-medium">
            <Wrench className="h-4 w-4" /> Advanced: raw commands
          </div>
          <p className="mt-1 text-sm text-muted-foreground">
            For experts. Enter the command script in hex for each application yourself.
          </p>
        </button>
      </div>
    </div>
  )
}

// ---------- Step 2 (template): parameters with live preview

function BuildPreview({ template, values, ready }: { template: Template; values: ParamValues; ready: boolean }) {
  const [debounced, setDebounced] = useState(values)
  useEffect(() => {
    const t = setTimeout(() => setDebounced(values), 400)
    return () => clearTimeout(t)
  }, [values])
  const payload = useMemo(() => paramPayload(template.params ?? [], debounced), [template, debounced])
  const settled = debounced === values
  const q = useQuery({
    queryKey: ["template-build", template.id, payload],
    queryFn: () => templatesAPI.build(template.id, payload),
    enabled: ready && settled,
    retry: false,
  })
  return (
    <Card>
      <CardHeader>
        <CardTitle>Preview</CardTitle>
        <CardDescription>The commands the card will receive, built by the engine.</CardDescription>
      </CardHeader>
      <CardContent className="space-y-3">
        {!ready ? (
          <Notice>Fill in the values to see the commands.</Notice>
        ) : q.isLoading || (!settled && !q.data) ? (
          <Loading label="Building" />
        ) : q.error ? (
          <ErrorBox error={q.error} />
        ) : q.data ? (
          <BuildView build={q.data} />
        ) : null}
      </CardContent>
    </Card>
  )
}

function BuildView({ build }: { build: TemplateBuild }) {
  return (
    <div className="space-y-3">
      <p className="text-sm font-medium">{build.summary}</p>
      <ol className="space-y-2">
        {build.apdus.map((a, i) => (
          <li key={i} className="space-y-1">
            <p className="text-xs text-muted-foreground">
              {i + 1}. {a.description}
            </p>
            <Hex value={a.apdu_hex} />
          </li>
        ))}
      </ol>
      <div className="space-y-1 border-t pt-3">
        <p className="text-xs text-muted-foreground">Whole script</p>
        <Hex value={build.script_hex} />
      </div>
    </div>
  )
}

// ---------- Step 2 (raw): commands

function RawCommandsStep({
  commands,
  setCommands,
  appOptions,
  showProblems,
  problems,
}: {
  commands: RawCommand[]
  setCommands: (c: RawCommand[]) => void
  appOptions: AppOption[]
  showProblems: boolean
  problems: Record<number, string>
}) {
  const scripts = useQuery({ queryKey: ["scripts"], queryFn: scriptsAPI.list })
  const update = (key: number, patch: Partial<RawCommand>) =>
    setCommands(commands.map((c) => (c.key === key ? { ...c, ...patch } : c)))

  return (
    <div className="space-y-4">
      <Help>
        Each command is a script in TS 102 226 compact format (one or more APDUs back to back), sent to one application.
        Commands run in this order.
      </Help>
      {commands.map((c, i) => {
        const id = `raw-${c.key}`
        return (
          <Card key={c.key}>
            <CardContent className="space-y-3 pt-6">
              <div className="flex items-center justify-between">
                <h3 className="text-sm font-semibold">Command {i + 1}</h3>
                {commands.length > 1 && (
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    onClick={() => setCommands(commands.filter((x) => x.key !== c.key))}
                    aria-label={`Remove command ${i + 1}`}
                  >
                    <Trash2 className="h-4 w-4" />
                  </Button>
                )}
              </div>
              <div className="space-y-1.5">
                <Label htmlFor={`${id}-app`}>Application (TAR)</Label>
                <NativeSelect id={`${id}-app`} value={c.application_id} onChange={(e) => update(c.key, { application_id: e.target.value })}>
                  <option value="">Choose an application</option>
                  {appOptions.map((o) => (
                    <option key={o.app.id} value={o.app.id}>
                      {appLabel(o)}
                    </option>
                  ))}
                </NativeSelect>
                <Help>TAR: which application on the SIM receives the command.</Help>
              </div>
              <div className="space-y-1.5">
                <div className="flex items-end justify-between gap-2">
                  <Label htmlFor={`${id}-hex`}>Script (hex)</Label>
                  {(scripts.data?.data.length ?? 0) > 0 && (
                    <NativeSelect
                      aria-label="Load a saved script"
                      className="h-8 w-56 text-xs"
                      value=""
                      onChange={(e) => {
                        const s = scripts.data?.data.find((x) => x.id === e.target.value)
                        if (s) update(c.key, { script: s.commands })
                      }}
                    >
                      <option value="">Load a saved script</option>
                      {scripts.data?.data.map((s) => (
                        <option key={s.id} value={s.id}>
                          {s.name}
                        </option>
                      ))}
                    </NativeSelect>
                  )}
                </div>
                <textarea
                  id={`${id}-hex`}
                  rows={5}
                  spellCheck={false}
                  value={c.script}
                  onChange={(e) => update(c.key, { script: e.target.value })}
                  placeholder="00a40004026f7b 00d600000c..."
                  aria-invalid={showProblems && problems[c.key] ? true : undefined}
                  className="flex w-full rounded-md border border-input bg-well px-3 py-2 font-mono text-sm focus-visible:border-info focus-visible:shadow-none"
                />
                <Help>Spaces and line breaks are ignored.</Help>
                <FieldError message={showProblems ? problems[c.key] : null} />
              </div>
              <label className="flex items-center gap-2 text-sm">
                <input
                  type="checkbox"
                  className="h-4 w-4"
                  checked={c.expect_response}
                  onChange={(e) => update(c.key, { expect_response: e.target.checked })}
                />
                Wait for the card&apos;s PoR before the next command
              </label>
            </CardContent>
          </Card>
        )
      })}
      <Button
        type="button"
        variant="outline"
        onClick={() =>
          setCommands([...commands, { key: Date.now(), application_id: commands[0]?.application_id ?? "", script: "", expect_response: true }])
        }
      >
        <Plus className="mr-2 h-4 w-4" /> Add command
      </Button>
    </div>
  )
}

// ---------- Page

function NewCampaign() {
  const router = useRouter()
  const [step, setStep] = useState(1)
  const [choice, setChoice] = useState<string | null>(null)
  const [values, setValues] = useState<ParamValues>({})
  const [rawCommands, setRawCommands] = useState<RawCommand[]>([
    { key: 1, application_id: "", script: "", expect_response: true },
  ])
  const [applicationId, setApplicationId] = useState("")
  const [selected, setSelected] = useState<Map<string, SimCard>>(new Map())
  const [name, setName] = useState("")
  const [maxAttempts, setMaxAttempts] = useState("1")
  const [throttle, setThrottle] = useState("")
  const [startAt, setStartAt] = useState("") // datetime-local in the browser's time zone; empty: start now
  const [win, setWin] = useState<WindowForm | null>(null) // null until the engine's default window is known
  const [showProblems, setShowProblems] = useState(false)

  const templates = useQuery({ queryKey: ["templates"], queryFn: templatesAPI.list, staleTime: 60_000 })
  const files = useQuery({ queryKey: ["files"], queryFn: templatesAPI.files, staleTime: 60_000 })
  const profiles = useQuery({ queryKey: ["profiles", "all"], queryFn: () => profilesAPI.list() })
  const settings = useQuery({ queryKey: ["settings"], queryFn: settingsAPI.get, staleTime: 60_000 })
  // New campaigns start with the engine's default send window.
  useEffect(() => {
    if (win === null && (settings.data || settings.error)) setWin(windowForm(settings.data?.default_send_window))
  }, [settings.data, settings.error, win])
  const sendWindow = win ?? windowForm(null)

  const mode: Mode = choice === RAW_ID ? "raw" : "template"
  const template = templates.data?.find((t) => t.id === choice) ?? null
  const params = template?.params ?? []

  const appOptions: AppOption[] = useMemo(
    () => (profiles.data?.data ?? []).flatMap((p) => (p.applications ?? []).map((app) => ({ app, profile: p }))),
    [profiles.data]
  )
  const appById = useMemo(() => new Map(appOptions.map((o) => [o.app.id, o])), [appOptions])

  const problems = useMemo(() => paramProblems(params, values), [params, values])
  const paramsReady = Object.keys(problems).length === 0

  const rawProblems = useMemo(() => {
    const out: Record<number, string> = {}
    for (const c of rawCommands) {
      if (!c.application_id) out[c.key] = "Choose an application."
      else {
        const e = hexProblem(c.script, { label: "The script" })
        if (e) out[c.key] = e
      }
    }
    return out
  }, [rawCommands])
  const rawProfiles = new Set(rawCommands.map((c) => appById.get(c.application_id)?.profile.id).filter(Boolean))
  const rawProfileProblem =
    rawProfiles.size > 1 ? "All commands must use applications of the same profile, because each card has one profile." : null

  const targetProfileId =
    mode === "template" ? appById.get(applicationId)?.profile.id : (Array.from(rawProfiles)[0] as string | undefined)

  const chosenApp = appById.get(applicationId)

  // With a single application there is nothing to choose.
  useEffect(() => {
    if (step === 3 && mode === "template" && !applicationId && appOptions.length === 1) setApplicationId(appOptions[0].app.id)
    if (mode === "raw" && appOptions.length === 1 && rawCommands.some((c) => !c.application_id)) {
      setRawCommands(rawCommands.map((c) => (c.application_id ? c : { ...c, application_id: appOptions[0].app.id })))
    }
  }, [step, mode, applicationId, appOptions, rawCommands])

  function choose(id: string) {
    setChoice(id)
    const t = templates.data?.find((x) => x.id === id)
    setValues(initialParamValues(t?.params ?? []))
    setShowProblems(false)
    setSelected(new Map())
    if (!name || name === templates.data?.find((x) => x.id === choice)?.name) {
      setName(t ? t.name : "")
    }
  }

  function next() {
    if (step === 1 && !choice) return
    if (step === 2) {
      if (mode === "template" && !paramsReady) {
        setShowProblems(true)
        return
      }
      if (mode === "raw" && (Object.keys(rawProblems).length > 0 || rawProfileProblem)) {
        setShowProblems(true)
        return
      }
    }
    if (step === 3) {
      if (mode === "template" && !applicationId) {
        setShowProblems(true)
        return
      }
      if (selected.size === 0) {
        setShowProblems(true)
        return
      }
    }
    setShowProblems(false)
    setStep(step + 1)
  }

  const attemptsProblem = /^\d+$/.test(maxAttempts) && +maxAttempts >= 1 && +maxAttempts <= 10 ? null : "Enter 1 to 10."
  const nameProblem = name.trim() ? null : "Give the campaign a name."
  const throttleProblem = throttleError(throttle)
  const startAtProblem = startAt && !(new Date(startAt).getTime() > Date.now()) ? "Choose a time in the future." : null
  const windowError = windowProblem(sendWindow)

  const create = useMutation({
    mutationFn: (start: boolean) => {
      const body: CreateCampaignBody = {
        name: name.trim(),
        card_ids: Array.from(selected.keys()),
        max_attempts: parseInt(maxAttempts, 10),
        start,
      }
      if (throttle.trim()) body.throttle_sms_per_sec = parseInt(throttle, 10)
      if (startAt && start) body.scheduled_at = new Date(startAt).toISOString()
      body.send_window = windowBody(sendWindow)
      if (mode === "template" && template) {
        body.template = { id: template.id, params: paramPayload(params, values) }
        body.application_id = applicationId
      } else {
        body.commands = rawCommands.map((c) => ({
          application_id: c.application_id,
          script_hex: normalizeHex(c.script),
          expect_response: c.expect_response,
        }))
      }
      return campaignsAPI.create(body)
    },
    onSuccess: (c) => router.push(`/campaigns/view/?id=${c.id}`),
  })

  function submit(start: boolean) {
    if (nameProblem || attemptsProblem || throttleProblem || windowError || (start && startAtProblem)) {
      setShowProblems(true)
      return
    }
    create.mutate(start)
  }

  const stepLabels = ["Template", mode === "raw" ? "Commands" : "Values", "Cards", "Review"]
  const busyCount = Array.from(selected.values()).filter((c) => c.busy_campaign_id).length

  if (templates.isLoading || profiles.isLoading) return <Loading />
  if (templates.error) return <ErrorBox error={templates.error} />
  if (profiles.error) return <ErrorBox error={profiles.error} />

  return (
    <div className="max-w-5xl">
      <PageHeader
        back={<BackLink href="/campaigns/">Campaigns</BackLink>}
        title="New campaign"
        description="Send commands to one or more SIM cards over SMS."
      />
      <Steps steps={stepLabels} current={step} />

      {step === 1 && <TemplateStep templates={templates.data ?? []} chosen={choice} onChoose={choose} />}

      {step === 2 && mode === "template" && template && (
        <div className="grid gap-6 lg:grid-cols-2">
          <Card>
            <CardHeader>
              <CardTitle>{template.name}</CardTitle>
              <CardDescription>{template.description}</CardDescription>
            </CardHeader>
            <CardContent>
              {params.length === 0 ? (
                <Notice>This template has no values to fill in.</Notice>
              ) : (
                <TemplateParamsForm
                  params={params}
                  values={values}
                  onChange={setValues}
                  files={files.data ?? []}
                  problems={problems}
                  showProblems={showProblems}
                />
              )}
            </CardContent>
          </Card>
          <BuildPreview template={template} values={values} ready={paramsReady} />
        </div>
      )}

      {step === 2 && mode === "raw" && (
        <>
          <RawCommandsStep
            commands={rawCommands}
            setCommands={setRawCommands}
            appOptions={appOptions}
            showProblems={showProblems}
            problems={rawProblems}
          />
          {rawProfileProblem && <ErrorBox className="mt-4" error={rawProfileProblem} />}
        </>
      )}

      {step === 3 && (
        <div className="space-y-6">
          {mode === "template" && (
            <Card>
              <CardHeader>
                <CardTitle>Application</CardTitle>
                <CardDescription>TAR: which application on the SIM receives the command.</CardDescription>
              </CardHeader>
              <CardContent className="space-y-2">
                <Label htmlFor="app" className="sr-only">
                  Application
                </Label>
                <NativeSelect
                  id="app"
                  value={applicationId}
                  onChange={(e) => {
                    setApplicationId(e.target.value)
                    setSelected(new Map())
                  }}
                  className="max-w-xl"
                >
                  <option value="">Choose an application</option>
                  {appOptions.map((o) => (
                    <option key={o.app.id} value={o.app.id}>
                      {appLabel(o)}
                    </option>
                  ))}
                </NativeSelect>
                <FieldError message={showProblems && !applicationId ? "Choose an application." : null} />
                {appOptions.length === 0 && (
                  <Notice>No profile has an application yet. Create one on the Profiles page or while registering a card.</Notice>
                )}
                {chosenApp && template?.category === "rfm" && !isUsimRfmTar(chosenApp.app.tar) && (
                  <p className="text-sm text-warn">
                    TAR {chosenApp.app.tar} is not a USIM RFM TAR (b00010–b0001f). The templates select files in ADF.USIM, so the
                    card may answer &quot;file not found&quot;.
                  </p>
                )}
              </CardContent>
            </Card>
          )}
          {targetProfileId ? (
            <Card>
              <CardHeader>
                <CardTitle>Cards</CardTitle>
                <CardDescription>
                  Cards with the profile {appById.get(mode === "template" ? applicationId : rawCommands[0].application_id)?.profile.name}. A
                  card works on one campaign at a time; a busy card waits its turn.
                </CardDescription>
              </CardHeader>
              <CardContent>
                <CardPicker profileId={targetProfileId} selected={selected} onChange={setSelected} />
                <FieldError message={showProblems && selected.size === 0 ? "Choose at least one card." : null} />
              </CardContent>
            </Card>
          ) : null}
        </div>
      )}

      {step === 4 && (
        <div className="grid gap-6 lg:grid-cols-2">
          <Card>
            <CardHeader>
              <CardTitle>Review</CardTitle>
            </CardHeader>
            <CardContent className="space-y-4">
              <div className="space-y-1.5">
                <Label htmlFor="name">Campaign name</Label>
                <Input id="name" value={name} onChange={(e) => setName(e.target.value)} aria-invalid={showProblems && !!nameProblem} />
                <FieldError message={showProblems ? nameProblem : null} />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="attempts">Attempts per card</Label>
                <Input
                  id="attempts"
                  inputMode="numeric"
                  className="w-24"
                  value={maxAttempts}
                  onChange={(e) => setMaxAttempts(e.target.value)}
                  aria-describedby="attempts-help"
                />
                <Help id="attempts-help">How often a card is sent the commands before it counts as failed. 1 means no retry.</Help>
                <FieldError message={showProblems ? attemptsProblem : null} />
              </div>
              <ThrottleField id="throttle" value={throttle} onChange={setThrottle} problem={showProblems ? throttleProblem : null} />
              <div className="space-y-1.5">
                <Label htmlFor="start-at">Start</Label>
                <Input
                  id="start-at"
                  type="datetime-local"
                  className="w-64"
                  value={startAt}
                  onChange={(e) => setStartAt(e.target.value)}
                  aria-describedby="start-at-help"
                />
                <Help id="start-at-help">
                  Empty: Run now starts at once. With a time the campaign waits and starts then ({localZone()}). The time can be moved or cancelled until it starts.
                </Help>
                <FieldError message={showProblems ? startAtProblem : null} />
              </div>
              <SendWindowFields id="window" value={sendWindow} onChange={setWin} showProblem={showProblems} />
              <DefinitionList
                items={[
                  ["What", mode === "template" ? template?.name : "Raw commands"],
                  ...(mode === "template"
                    ? ([["Application", chosenApp ? appLabel(chosenApp) : "—"]] as [string, string][])
                    : ([] as [string, string][])),
                  [
                    "Cards",
                    <span key="c">
                      {selected.size}
                      {busyCount > 0 && (
                        <StatusPill tone="warning" className="ml-2">
                          {busyCount} busy — will queue
                        </StatusPill>
                      )}
                    </span>,
                  ],
                ]}
              />
              <ul className="max-h-40 overflow-auto rounded border p-2 font-mono text-xs">
                {Array.from(selected.values()).map((c) => (
                  <li key={c.id}>
                    {c.iccid} · {c.msisdn}
                  </li>
                ))}
              </ul>
            </CardContent>
          </Card>
          {mode === "template" && template ? (
            <BuildPreview template={template} values={values} ready={paramsReady} />
          ) : (
            <Card>
              <CardHeader>
                <CardTitle>Commands</CardTitle>
              </CardHeader>
              <CardContent className="space-y-3">
                {rawCommands.map((c, i) => {
                  const o = appById.get(c.application_id)
                  return (
                    <div key={c.key} className="space-y-1">
                      <p className="text-xs text-muted-foreground">
                        {i + 1}. {o ? appLabel(o) : "—"}
                        {c.expect_response ? "" : " · does not wait for PoR"}
                      </p>
                      <Hex value={normalizeHex(c.script)} />
                    </div>
                  )
                })}
              </CardContent>
            </Card>
          )}
        </div>
      )}

      {create.error && <ErrorBox className="mt-6" error={errorText(create.error)} />}

      <div className="mt-6 flex items-center gap-2">
        {step > 1 && (
          <Button variant="outline" onClick={() => setStep(step - 1)}>
            Back
          </Button>
        )}
        {step < 4 && (
          <Button onClick={next} disabled={step === 1 && !choice}>
            Next
          </Button>
        )}
        {step === 4 && (
          <>
            <Button onClick={() => submit(true)} disabled={create.isPending}>
              {startAt ? "Schedule" : create.isPending ? "Starting" : "Run now"}
            </Button>
            <Button variant="outline" onClick={() => submit(false)} disabled={create.isPending}>
              Save as draft
            </Button>
          </>
        )}
      </div>
    </div>
  )
}

export default function NewCampaignPage() {
  return (
    <RequirePermission need="operate">
      <NewCampaign />
    </RequirePermission>
  )
}
