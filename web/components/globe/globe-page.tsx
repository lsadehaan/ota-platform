"use client"

// The globe page: picks a campaign or simulation, runs the simulation
// controls and campaign actions, and shows the globe through the same
// <idnteq-ota-campaign-globe> element other apps load from /ui/widgets.js.

import React, { useCallback, useEffect, useState } from "react"
import Link from "next/link"
import { useRouter, useSearchParams } from "next/navigation"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { campaignsAPI, errorText, settingsAPI } from "@/lib/api"
import { BASE } from "@/lib/base"
import { useWidget } from "@/lib/widgets"
import { useAuth } from "@/lib/auth"
import { fmt, simulationsAPI, type GlobeSummary } from "@/lib/globe"
import { IssueForm, NewSimulationForm } from "./forms"

export function GlobePage() {
  const params = useSearchParams()
  const router = useRouter()
  const { can } = useAuth()
  const qc = useQueryClient()
  const ready = useWidget("idnteq-ota-campaign-globe")
  const campaignId = params.get("campaign")
  const simulationId = campaignId ? null : params.get("simulation")
  const picked = campaignId ? `campaign:${campaignId}` : simulationId ? `simulation:${simulationId}` : ""

  // The globe is optional (Settings); while it is off the page says so.
  const settings = useQuery({ queryKey: ["settings"], queryFn: settingsAPI.get })
  const on = settings.data?.campaign_globe === true
  const campaigns = useQuery({
    queryKey: ["globe-campaigns"],
    queryFn: () => campaignsAPI.list({ page_size: 100 }),
    enabled: on,
  })
  const simulations = useQuery({
    queryKey: ["simulations"],
    queryFn: () => simulationsAPI.list(),
    refetchInterval: 5000,
    enabled: on,
  })

  // Open the newest running thing when nothing is picked.
  useEffect(() => {
    if (picked || !campaigns.data || !simulations.data) return
    const live = campaigns.data.data.find((c) => c.status === "running")
    if (live) router.replace(`/globe/?campaign=${live.id}`)
    else if (simulations.data[0]) router.replace(`/globe/?simulation=${simulations.data[0].id}`)
    else if (campaigns.data.data[0]) router.replace(`/globe/?campaign=${campaigns.data.data[0].id}`)
  }, [picked, campaigns.data, simulations.data, router])

  // The element reads with the page's session cookie and reports its summary,
  // which the page uses for the actions.
  const [summary, setSummary] = useState<GlobeSummary | null>(null)
  const [form, setForm] = useState<"none" | "new" | "issue">("none")
  const globe = useCallback((el: HTMLElement | null) => {
    if (!el) return
    el.addEventListener("globe-summary", (e) => setSummary((e as CustomEvent<GlobeSummary>).detail))
  }, [])
  useEffect(() => {
    setSummary(null)
    setForm("none")
  }, [picked])

  const act = useMutation({
    mutationFn: (fn: () => Promise<unknown>) => fn(),
    onSettled: () => {
      qc.invalidateQueries({ queryKey: ["simulations"] })
      qc.invalidateQueries({ queryKey: ["globe-campaigns"] })
    },
  })

  const sim = summary?.simulation
  const camp = summary?.campaign

  if (settings.data && !on) return <GlobeOff admin={can("admin")} />

  return (
    <div className="gp">
      <div className="gp-head">
        <div>
          <div className="gp-kicker">OTA platform</div>
          <h1>Campaign globe</h1>
          <p className="gp-lede">
            Where the SIMs of a campaign are and how each area is doing. Each glowing cell sums the SIMs in its area
            and takes the colour of its worst problem, so a failure that clusters in one place shows up as a hotspot.
          </p>
        </div>
        <div className="gp-bar">
          <select
            className="gp-select"
            aria-label="Campaign or simulation"
            value={picked}
            onChange={(e) => {
              const [kind, id] = e.target.value.split(":")
              router.push(`/globe/?${kind}=${id}`)
            }}
          >
            {!picked && <option value="">Choose a campaign</option>}
            <optgroup label="Campaigns">
              {(campaigns.data?.data ?? []).map((c) => (
                <option key={c.id} value={`campaign:${c.id}`}>
                  {c.name} ({c.status.replace(/_/g, " ")})
                </option>
              ))}
            </optgroup>
            <optgroup label="Simulations">
              {(simulations.data ?? []).map((x) => (
                <option key={x.id} value={`simulation:${x.id}`}>
                  Simulated: {x.name} ({x.status})
                </option>
              ))}
            </optgroup>
          </select>
          {can("operate") && <Link href="/campaigns/new/">New campaign</Link>}
          {can("operate") && (
            <button className="gp-btn" onClick={() => setForm(form === "new" ? "none" : "new")}>
              New simulation
            </button>
          )}
          {can("admin") && <Link href="/globe/locations/">Location tables</Link>}
        </div>
      </div>

      {form === "new" && (
        <NewSimulationForm
          onClose={() => setForm("none")}
          onCreated={(id) => {
            setForm("none")
            qc.invalidateQueries({ queryKey: ["simulations"] })
            router.push(`/globe/?simulation=${id}`)
          }}
        />
      )}
      {form === "issue" && sim && (
        <IssueForm simulationId={sim.id} onClose={() => setForm("none")} onAdded={() => setForm("none")} />
      )}

      {summary && (
        <div className="gp-bar">
          {camp && (
            <>
              <Link href={`/campaigns/view/?id=${camp.id}`}>Open campaign</Link>
              <span className="faint">{camp.status.replace(/_/g, " ")}</span>
              {can("operate") && (camp.status === "draft" || camp.status === "scheduled") && (
                <button className="gp-btn" disabled={act.isPending} onClick={() => act.mutate(() => campaignsAPI.start(camp.id))}>
                  Start
                </button>
              )}
              {can("operate") && camp.status === "running" && (
                <button className="gp-btn" disabled={act.isPending} onClick={() => act.mutate(() => campaignsAPI.pause(camp.id))}>
                  Pause
                </button>
              )}
              {can("operate") && camp.status === "paused" && (
                <button className="gp-btn" disabled={act.isPending} onClick={() => act.mutate(() => campaignsAPI.resume(camp.id))}>
                  Resume
                </button>
              )}
            </>
          )}
          {sim && (
            <>
              <span className="faint">
                Simulation {sim.status} · {fmt.format(sim.rate_per_sec)} results per second
              </span>
              {can("operate") && sim.status === "running" && (
                <button className="gp-btn" disabled={act.isPending} onClick={() => act.mutate(() => simulationsAPI.pause(sim.id))}>
                  Pause
                </button>
              )}
              {can("operate") && sim.status === "paused" && (
                <button className="gp-btn" disabled={act.isPending} onClick={() => act.mutate(() => simulationsAPI.resume(sim.id))}>
                  Resume
                </button>
              )}
              {can("operate") && (sim.status === "running" || sim.status === "paused") && (
                <button className="gp-btn" onClick={() => setForm(form === "issue" ? "none" : "issue")}>
                  Add a local issue
                </button>
              )}
              {can("operate") && sim.status !== "generating" && (
                <button
                  className="gp-btn danger"
                  disabled={act.isPending}
                  onClick={() => {
                    if (window.confirm(`Delete the simulation ${sim.name} and its ${fmt.format(sim.sims)} simulated SIMs?`))
                      act.mutate(() => simulationsAPI.delete(sim.id).then(() => router.replace("/globe/")))
                  }}
                >
                  Delete
                </button>
              )}
              {sim.status === "generating" && (
                <span className="faint">Creating {fmt.format(sim.sims)} simulated SIMs, about a minute per million.</span>
              )}
              {sim.status === "failed" && <span className="gp-error">The simulation failed: {sim.error}</span>}
            </>
          )}
          {!!act.error && <span className="gp-error">{errorText(act.error)}</span>}
        </div>
      )}

      <div className="gp-main">
        <div className="gp-panel">
          {picked ? (
            ready && (
              <idnteq-ota-campaign-globe
                key={picked}
                ref={globe}
                campaign={campaignId ?? undefined}
                simulation={simulationId ?? undefined}
                sim-link={`${BASE}/cards/view/?id={id}`}
                style={{ flex: 1, minWidth: 0 }}
              />
            )
          ) : (
            <div className="muted">
              {campaigns.isLoading || simulations.isLoading
                ? "Loading"
                : "No campaign yet. Create one under Campaigns or start a simulation."}
            </div>
          )}
        </div>

        <div className="gp-aside">
          <div className="gp-card">
            <div className="gp-cap" style={{ color: "var(--c-warn)" }}>
              Built for millions
            </div>
            <p>
              The server keeps running totals per map cell and outcome. The browser only gets cells, at most{" "}
              {fmt.format(summary?.max_cells ?? 20000)}, drawn with WebGL. Zooming in asks for smaller cells, down to
              about two kilometres. Single SIMs only appear in a list when you open a cell.
            </p>
          </div>
          <div className="gp-card">
            <div className="gp-cap" style={{ color: "var(--c-warn)" }}>
              Finding local issues
            </div>
            <p>
              Each cell and each region is compared with the rest of the campaign, per failure kind. One that fails at
              least three times as often, with enough SIMs to be sure, is flagged. Neighbouring flagged cells join into
              one issue, which lists what its failed SIMs share: radio cell, serving switch, card type.
            </p>
          </div>
          <div className="gp-card">
            <div className="gp-cap" style={{ color: "var(--c-accent)" }}>
              Where location comes from
            </div>
            <p>
              The SMSC reports the switch that serves each SIM with the delivery report, which gives the region. The SIM
              can add its radio cell to its reply, which gives a point within a few kilometres. The operator&apos;s
              switch and cell tables turn both into places.
            </p>
          </div>
        </div>
      </div>
    </div>
  )
}

function GlobeOff({ admin }: { admin: boolean }) {
  return (
    <div className="gp">
      <div className="gp-head">
        <div>
          <div className="gp-kicker">OTA platform</div>
          <h1>Campaign globe</h1>
          <p className="gp-lede">The campaign globe is off.</p>
          <p className="muted">
            {admin ? (
              <>
                An admin turns it on in <Link href="/settings/">Settings</Link>. It adds database load and slows campaigns down.
              </>
            ) : (
              "An admin can turn it on in the settings."
            )}
          </p>
        </div>
      </div>
    </div>
  )
}
