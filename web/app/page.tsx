"use client"

import React, { useEffect, useRef } from "react"
import Link from "next/link"
import { useRouter } from "next/navigation"
import { useQuery } from "@tanstack/react-query"
import { Plus } from "lucide-react"
import { Bar, BarChart, CartesianGrid, Legend, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Progress } from "@/components/ui/progress"
import { ErrorBox, Loading, Notice, PageHeader, StatusPill } from "@/components/common"
import { campaignsAPI, dashboardAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { useWidget } from "@/lib/widgets"
import { CAMPAIGN_STATUS_LABEL, campaignTone, formatClock, formatDateTime, isCampaignActive } from "@/lib/format"

function Kpi({ label, value, help }: { label: string; value: React.ReactNode; help: string }) {
  return (
    <Card>
      <CardContent className="p-5">
        <p className="text-sm text-muted-foreground">{label}</p>
        <p className="mt-1 text-2xl font-semibold tabular-nums">{value}</p>
        <p className="mt-1 text-xs text-muted-foreground">{help}</p>
      </CardContent>
    </Card>
  )
}

function Kpis() {
  const q = useQuery({ queryKey: ["dashboard", "kpis"], queryFn: dashboardAPI.kpis, refetchInterval: 10_000 })
  if (q.isLoading) return <Loading />
  if (q.error) return <ErrorBox error={q.error} />
  const k = q.data!
  return (
    <div className="grid grid-cols-2 gap-4 lg:grid-cols-4">
      <Kpi label="Cards" value={k.total_cards.toLocaleString()} help="Registered SIM cards" />
      <Kpi label="Running campaigns" value={k.active_campaigns} help={`${k.total_campaigns} campaigns in total`} />
      <Kpi label="SMS to cards today" value={k.messages_today.toLocaleString()} help="Since midnight UTC" />
      <Kpi
        label="Delivered"
        value={k.mt_messages > 0 ? `${k.success_rate.toFixed(1)}%` : "—"}
        help={`${k.delivered_messages.toLocaleString()} of ${k.mt_messages.toLocaleString()} SMS in the last 24 hours, ${k.undelivered_messages.toLocaleString()} not delivered, ${k.unknown_messages.toLocaleString()} unknown`}
      />
    </div>
  )
}

function Throughput() {
  const q = useQuery({ queryKey: ["dashboard", "throughput"], queryFn: dashboardAPI.throughput, refetchInterval: 15_000 })
  const data = (q.data ?? []).map((p) => ({
    time: formatClock(p.timestamp).slice(0, 5),
    sent: Math.round(p.sent * 100) / 100,
    delivered: Math.round(p.delivered * 100) / 100,
    failed: Math.round(p.failed * 100) / 100,
    unknown: Math.round(p.unknown * 100) / 100,
  }))
  return (
    <Card>
      <CardHeader>
        <CardTitle>SMS per second in the last hour</CardTitle>
      </CardHeader>
      <CardContent>
        {q.isLoading ? (
          <Loading />
        ) : q.error ? (
          <ErrorBox error={q.error} />
        ) : data.length === 0 ? (
          <p className="flex h-[260px] items-center justify-center text-sm text-muted-foreground">No SMS in the last hour.</p>
        ) : (
          <ResponsiveContainer width="100%" height={260}>
            <BarChart data={data}>
              <CartesianGrid strokeDasharray="3 3" stroke="var(--c-line)" />
              <XAxis dataKey="time" tick={{ fontSize: 11, fill: "var(--c-text-3)" }} tickLine={false} axisLine={false} interval="preserveStartEnd" />
              <YAxis tick={{ fontSize: 11, fill: "var(--c-text-3)" }} tickLine={false} axisLine={false} />
              <Tooltip
                contentStyle={{ backgroundColor: "var(--c-panel-solid)", border: "1px solid var(--c-line-2)", borderRadius: "var(--r-tile)", fontSize: 12 }}
                cursor={{ fill: "var(--c-well)" }}
              />
              <Legend />
              <Bar dataKey="sent" fill="var(--c-accent)" name="Sent" />
              <Bar dataKey="delivered" fill="var(--c-ok)" name="Delivered" />
              <Bar dataKey="failed" fill="var(--c-crit)" name="Not delivered" />
              <Bar dataKey="unknown" fill="var(--c-warn)" name="Unknown" />
            </BarChart>
          </ResponsiveContainer>
        )}
      </CardContent>
    </Card>
  )
}

/** The newest running campaign (else the newest) through the same element the IDNTEQ console shows. */
function CurrentCampaign() {
  const ready = useWidget("idnteq-ota-campaign-overview")
  const router = useRouter()
  const el = useRef<HTMLElement>(null)
  useEffect(() => {
    const node = el.current
    if (!node) return
    const open = (e: Event) => {
      const d = (e as CustomEvent<{ kind: string; id: string }>).detail
      if (d.kind !== "campaign") return
      e.preventDefault()
      router.push(`/campaigns/view/?id=${d.id}`)
    }
    node.addEventListener("idnteq-select", open)
    return () => node.removeEventListener("idnteq-select", open)
  }, [ready, router])
  return (
    <Card>
      <CardHeader>
        <CardTitle>Current campaign</CardTitle>
      </CardHeader>
      <CardContent>{ready ? <idnteq-ota-campaign-overview ref={el} /> : <Loading />}</CardContent>
    </Card>
  )
}

function RecentCampaigns() {
  const q = useQuery({
    queryKey: ["campaigns", "recent"],
    queryFn: () => campaignsAPI.list({ page_size: 6 }),
    refetchInterval: (query) => (query.state.data?.data.some((c) => isCampaignActive(c.status)) ? 2000 : 10_000),
  })
  return (
    <Card>
      <CardHeader>
        <CardTitle>Recent campaigns</CardTitle>
      </CardHeader>
      <CardContent className="space-y-3">
        {q.isLoading ? (
          <Loading />
        ) : q.error ? (
          <ErrorBox error={q.error} />
        ) : (q.data?.data.length ?? 0) === 0 ? (
          <Notice>No campaigns yet.</Notice>
        ) : (
          q.data!.data.map((c) => (
            <Link key={c.id} href={`/campaigns/view/?id=${c.id}`} className="block rounded-md border p-3 hover:bg-muted/50">
              <div className="flex items-center justify-between gap-2">
                <span className="truncate font-medium">{c.name}</span>
                <StatusPill tone={campaignTone(c.status)}>{CAMPAIGN_STATUS_LABEL[c.status] ?? c.status}</StatusPill>
              </div>
              <div className="mt-2 flex items-center gap-2">
                <Progress value={c.stats?.progress_percent ?? 0} className="h-1.5" aria-label="Progress" />
                <span className="text-xs tabular-nums text-muted-foreground">
                  {c.stats?.completed ?? 0}/{c.stats?.total ?? 0}
                </span>
              </div>
            </Link>
          ))
        )}
      </CardContent>
    </Card>
  )
}

function Activity() {
  const q = useQuery({ queryKey: ["dashboard", "activity"], queryFn: dashboardAPI.activity, refetchInterval: 5000 })
  return (
    <Card>
      <CardHeader>
        <CardTitle>Latest messages</CardTitle>
      </CardHeader>
      <CardContent>
        {q.isLoading ? (
          <Loading />
        ) : q.error ? (
          <ErrorBox error={q.error} />
        ) : (q.data?.length ?? 0) === 0 ? (
          <Notice>No messages yet.</Notice>
        ) : (
          <ul className="divide-y text-sm">
            {q.data!.slice(0, 12).map((a) => (
              <li key={a.id} className="flex items-center justify-between gap-3 py-2">
                <span>
                  <span className="text-muted-foreground">{a.direction === "MT" ? "To" : "From"}</span>{" "}
                  <Link href={`/cards/view/?id=${a.card_id}`} className="font-mono text-xs hover:underline">
                    {a.msisdn || a.iccid}
                  </Link>
                </span>
                <span className="text-xs text-muted-foreground">
                  {a.dlr_status || a.status} · {formatDateTime(a.created_at)}
                </span>
              </li>
            ))}
          </ul>
        )}
      </CardContent>
    </Card>
  )
}

export default function DashboardPage() {
  const { can } = useAuth()
  return (
    <div className="space-y-6">
      <PageHeader
        title="Dashboard"
        description="Send commands to SIM cards over SMS (OTA) and follow each card's answer."
        actions={
          can("operate") && (
            <>
              <Button variant="outline" asChild>
                <Link href="/cards/new/">
                  <Plus className="mr-2 h-4 w-4" /> Register a card
                </Link>
              </Button>
              <Button asChild>
                <Link href="/campaigns/new/">
                  <Plus className="mr-2 h-4 w-4" /> New campaign
                </Link>
              </Button>
            </>
          )
        }
      />
      <Kpis />
      <div className="grid gap-6 lg:grid-cols-3">
        <div className="space-y-6 lg:col-span-2">
          <Throughput />
          <Activity />
        </div>
        <div className="space-y-6">
          <CurrentCampaign />
          <RecentCampaigns />
        </div>
      </div>
    </div>
  )
}
