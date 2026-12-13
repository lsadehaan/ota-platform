"use client"

import React, { useState } from "react"
import Link from "next/link"
import { useQuery } from "@tanstack/react-query"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { DefinitionList, ErrorBox, Loading, NativeSelect, Notice, PageHeader, StatusPill } from "@/components/common"
import { scp81API } from "@/lib/api"
import { formatDateTime } from "@/lib/format"
import type { SCP81Session } from "@/lib/types"

const TONE = { connected: "info", interrupted: "warning", completed: "success", failed: "danger" } as const

function duration(s: SCP81Session): string {
  if (!s.finished_at) return "open"
  const ms = new Date(s.finished_at).getTime() - new Date(s.created_at).getTime()
  return ms < 1000 ? `${ms} ms` : `${(ms / 1000).toFixed(1)} s`
}

interface Step {
  name?: string
  status?: string
}

function steps(s: SCP81Session): string {
  if (!Array.isArray(s.steps) || s.steps.length === 0) return "—"
  const list = s.steps as Step[]
  const ok = list.filter((x) => x.status === "ok" || x.status === "completed").length
  return `${ok} of ${list.length}`
}

export default function SCP81SessionsPage() {
  const [status, setStatus] = useState("")
  const st = useQuery({ queryKey: ["scp81"], queryFn: scp81API.status })
  const enabled = st.data?.enabled === true
  const sessions = useQuery({
    queryKey: ["scp81", "sessions", "all", status],
    queryFn: () => scp81API.sessions({ status, limit: 200 }),
    enabled,
    refetchInterval: 5000,
  })
  if (st.isLoading) return <Loading />
  const rows = sessions.data ?? []
  return (
    <div className="max-w-6xl space-y-6">
      <PageHeader
        title="SCP81 sessions"
        description="Admin sessions over HTTPS: a card opens TLS with its PSK to the admin server, which then sends it the campaign's scripts."
      />
      <ErrorBox error={st.error} />
      {st.data && !enabled && <Notice>SCP81 is not set up on this engine (SCP81_SOCKET_DIR), so there are no admin sessions.</Notice>}
      {enabled && (
        <>
          <Card>
            <CardHeader>
              <CardTitle>Admin server</CardTitle>
              <CardDescription>Where the trigger SMS tells cards to connect, unless a card or its group says otherwise.</CardDescription>
            </CardHeader>
            <CardContent>
              <DefinitionList
                items={[
                  ["Connect to", st.data?.connect_ip ? `${st.data.connect_ip}:${st.data.connect_port}` : "not set"],
                  ["HTTP host", st.data?.http_host || "—"],
                  ["Admin path", <span key="p" className="font-mono text-xs">{st.data?.admin_path ?? "—"}</span>],
                  ["RFM application", <span key="r" className="font-mono text-xs">{st.data?.rfm_aid ?? "—"}</span>],
                ]}
              />
            </CardContent>
          </Card>
          <Card>
            <CardHeader>
              <CardTitle>Sessions</CardTitle>
              <CardDescription>Newest first, at most 200.</CardDescription>
            </CardHeader>
            <CardContent className="space-y-3">
              <div className="w-56 space-y-1.5">
                <Label htmlFor="scp81-status">Status</Label>
                <NativeSelect id="scp81-status" value={status} onChange={(e) => setStatus(e.target.value)}>
                  <option value="">All</option>
                  <option value="connected">Connected</option>
                  <option value="completed">Completed</option>
                  <option value="interrupted">Interrupted</option>
                  <option value="failed">Failed</option>
                </NativeSelect>
              </div>
              <ErrorBox error={sessions.error} />
              {sessions.isLoading ? (
                <Loading />
              ) : rows.length === 0 ? (
                <Notice>No sessions{status ? ` with status ${status}` : ""}.</Notice>
              ) : (
                <div className="rounded-md border">
                  <Table>
                    <TableHeader>
                      <TableRow>
                        <TableHead>Started</TableHead>
                        <TableHead>Card</TableHead>
                        <TableHead>Campaign</TableHead>
                        <TableHead>Status</TableHead>
                        <TableHead>TLS</TableHead>
                        <TableHead>Scripts</TableHead>
                        <TableHead>Time</TableHead>
                        <TableHead>Error</TableHead>
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {rows.map((s) => (
                        <TableRow key={s.id}>
                          <TableCell className="text-xs">{formatDateTime(s.created_at)}</TableCell>
                          <TableCell>
                            <Link href={`/cards/view/?id=${s.card_id}`} className="font-mono text-xs text-primary hover:underline">
                              {s.iccid || s.card_id}
                            </Link>
                          </TableCell>
                          <TableCell className="text-xs">
                            {s.campaign_id ? (
                              <Link href={`/campaigns/view/?id=${s.campaign_id}`} className="text-primary hover:underline">
                                {s.campaign_name ?? "campaign"}
                              </Link>
                            ) : (
                              "—"
                            )}
                          </TableCell>
                          <TableCell>
                            <StatusPill tone={TONE[s.status as keyof typeof TONE] ?? "info"}>{s.status}</StatusPill>
                            {s.resumes > 0 && <span className="ml-1 text-xs text-muted-foreground">resumed {s.resumes}×</span>}
                          </TableCell>
                          <TableCell className="text-xs">
                            {s.tls_version ?? ""} {s.cipher ?? "—"}
                            {s.max_fragment_length ? ` · MFL ${s.max_fragment_length}` : ""}
                          </TableCell>
                          <TableCell className="tabular-nums text-xs">{steps(s)}</TableCell>
                          <TableCell className="tabular-nums text-xs">{duration(s)}</TableCell>
                          <TableCell className="max-w-64 text-xs wrap-anywhere">{s.error ?? ""}</TableCell>
                        </TableRow>
                      ))}
                    </TableBody>
                  </Table>
                </div>
              )}
            </CardContent>
          </Card>
        </>
      )}
    </div>
  )
}
