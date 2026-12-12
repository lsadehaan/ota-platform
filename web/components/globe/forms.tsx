"use client"

import React, { useState } from "react"
import { errorText } from "@/lib/api"
import { FAILURES, OUTCOME_LABEL, simulationsAPI, type IssueSpec, type Outcome } from "@/lib/globe"

interface IssueFields {
  lat: string
  lon: string
  radius_km: string
  outcome: Outcome
  rate: string
  card_type: string
}

function IssueInputs({ v, set }: { v: IssueFields; set: (v: IssueFields) => void }) {
  const field = (k: keyof IssueFields) => (e: React.ChangeEvent<HTMLInputElement | HTMLSelectElement>) =>
    set({ ...v, [k]: e.target.value })
  return (
    <>
      <label>
        Latitude
        <input className="gp-input" inputMode="decimal" value={v.lat} onChange={field("lat")} />
      </label>
      <label>
        Longitude
        <input className="gp-input" inputMode="decimal" value={v.lon} onChange={field("lon")} />
      </label>
      <label>
        Radius in km
        <input className="gp-input" inputMode="decimal" value={v.radius_km} onChange={field("radius_km")} />
      </label>
      <label>
        Share of SIMs hit (0 to 1)
        <input className="gp-input" inputMode="decimal" value={v.rate} onChange={field("rate")} />
      </label>
      <label>
        Outcome of the hit SIMs
        <select className="gp-select" value={v.outcome} onChange={field("outcome")}>
          {FAILURES.map((o) => (
            <option key={o} value={o}>
              {OUTCOME_LABEL[o]}
            </option>
          ))}
        </select>
      </label>
      <label>
        Only this card type (Batch A to E, optional)
        <input className="gp-input" value={v.card_type} onChange={field("card_type")} />
      </label>
    </>
  )
}

function toIssue(v: IssueFields): IssueSpec {
  return {
    lat: Number(v.lat),
    lon: Number(v.lon),
    radius_km: Number(v.radius_km),
    outcome: v.outcome,
    rate: Number(v.rate),
    ...(v.card_type.trim() ? { card_type: v.card_type.trim() } : {}),
  }
}

const SAO_PAULO: IssueFields = { lat: "-23.55", lon: "-46.63", radius_km: "60", outcome: "refused", rate: "0.08", card_type: "" }

export function NewSimulationForm({ onClose, onCreated }: { onClose: () => void; onCreated: (id: string) => void }) {
  const [name, setName] = useState("Applet update")
  const [sims, setSims] = useState("5000000")
  const [rate, setRate] = useState("2000")
  const [start, setStart] = useState("60")
  const [withIssue, setWithIssue] = useState(true)
  const [issue, setIssue] = useState<IssueFields>(SAO_PAULO)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<unknown>(null)
  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    setBusy(true)
    setError(null)
    try {
      const s = await simulationsAPI.create({
        name,
        sims: Number(sims),
        rate_per_sec: Number(rate),
        start_percent: Number(start),
        issues: withIssue ? [toIssue(issue)] : [],
      })
      onCreated(s.id)
    } catch (err) {
      setError(err)
    } finally {
      setBusy(false)
    }
  }
  return (
    <form className="gp-card" onSubmit={submit} aria-label="New simulation">
      <span className="gp-cap" style={{ color: "var(--c-warn)" }}>
        New simulation
      </span>
      <p>
        Made-up SIMs spread over the world&apos;s populated areas, with outcomes drawn at random and an optional local
        issue. It runs on this engine and never touches cards or campaigns.
      </p>
      <div className="gp-form">
        <label className="wide">
          Name
          <input className="gp-input" value={name} onChange={(e) => setName(e.target.value)} required maxLength={200} />
        </label>
        <label>
          SIMs (up to 10,000,000)
          <input className="gp-input" inputMode="numeric" value={sims} onChange={(e) => setSims(e.target.value)} />
        </label>
        <label>
          Results per second
          <input className="gp-input" inputMode="numeric" value={rate} onChange={(e) => setRate(e.target.value)} />
        </label>
        <label>
          Already sent at the start (%)
          <input className="gp-input" inputMode="decimal" value={start} onChange={(e) => setStart(e.target.value)} />
        </label>
        <label style={{ flexDirection: "row", alignItems: "center", gap: 8 }}>
          <input type="checkbox" checked={withIssue} onChange={(e) => setWithIssue(e.target.checked)} />
          With a local issue
        </label>
        {withIssue && <IssueInputs v={issue} set={setIssue} />}
      </div>
      {!!error && <div className="gp-error">{errorText(error)}</div>}
      <div className="gp-bar">
        <button className="gp-btn primary" type="submit" disabled={busy}>
          {busy ? "Creating" : "Create simulation"}
        </button>
        <button className="gp-btn" type="button" onClick={onClose}>
          Cancel
        </button>
      </div>
    </form>
  )
}

export function IssueForm({
  simulationId,
  onClose,
  onAdded,
}: {
  simulationId: string
  onClose: () => void
  onAdded: () => void
}) {
  const [issue, setIssue] = useState<IssueFields>({
    lat: "48.85",
    lon: "2.35",
    radius_km: "40",
    outcome: "not_delivered",
    rate: "0.25",
    card_type: "",
  })
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<unknown>(null)
  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    setBusy(true)
    setError(null)
    try {
      await simulationsAPI.addIssue(simulationId, toIssue(issue))
      onAdded()
    } catch (err) {
      setError(err)
    } finally {
      setBusy(false)
    }
  }
  return (
    <form className="gp-card" onSubmit={submit} aria-label="Add a local issue">
      <span className="gp-cap" style={{ color: "var(--c-crit-2)" }}>
        Add a local issue
      </span>
      <p>From now on, this share of the SIMs in the area that get a result take the chosen failure.</p>
      <div className="gp-form">
        <IssueInputs v={issue} set={setIssue} />
      </div>
      {!!error && <div className="gp-error">{errorText(error)}</div>}
      <div className="gp-bar">
        <button className="gp-btn primary" type="submit" disabled={busy}>
          Add the issue
        </button>
        <button className="gp-btn" type="button" onClick={onClose}>
          Cancel
        </button>
      </div>
    </form>
  )
}
