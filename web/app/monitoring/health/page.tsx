"use client"

import React from "react"
import Link from "next/link"
import { useQuery } from "@tanstack/react-query"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { ErrorBox, Loading, Notice, PageHeader, StatusPill } from "@/components/common"
import { monitoringAPI } from "@/lib/api"
import { formatDateTime } from "@/lib/format"
import type { ErrorCount } from "@/lib/types"

function CountList({ title, help, items }: { title: string; help: string; items: ErrorCount[] }) {
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">{title}</CardTitle>
        <CardDescription>{help}</CardDescription>
      </CardHeader>
      <CardContent>
        {items.length === 0 ? (
          <p className="text-sm text-muted-foreground">None.</p>
        ) : (
          <ul className="space-y-1 text-sm">
            {items.map((i) => (
              <li key={i.key} className="flex justify-between gap-4">
                <span className="font-mono text-xs">{i.key || "(empty)"}</span>
                <span className="tabular-nums">{i.count}</span>
              </li>
            ))}
          </ul>
        )}
      </CardContent>
    </Card>
  )
}

export default function SystemPage() {
  const health = useQuery({ queryKey: ["health"], queryFn: monitoringAPI.health, refetchInterval: 10_000, retry: false })
  const errors = useQuery({ queryKey: ["errors"], queryFn: monitoringAPI.errors, refetchInterval: 30_000 })

  return (
    <div className="space-y-6">
      <PageHeader title="System" description="Engine health and the errors of the last 24 hours." />
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-3 text-base">
            Health
            {health.data && <StatusPill tone={health.data.status === "healthy" ? "success" : "danger"}>{health.data.status}</StatusPill>}
          </CardTitle>
          {health.data && <CardDescription>Checked {formatDateTime(health.data.timestamp)}</CardDescription>}
        </CardHeader>
        <CardContent>
          {health.isLoading ? (
            <Loading />
          ) : health.error ? (
            <ErrorBox error={health.error} />
          ) : (
            <div className="rounded-md border">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Part</TableHead>
                    <TableHead>State</TableHead>
                    <TableHead>Answer time</TableHead>
                    <TableHead>Details</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {health.data!.components.map((c) => (
                    <TableRow key={c.name}>
                      <TableCell>{c.name}</TableCell>
                      <TableCell>
                        <StatusPill tone={c.status === "up" ? "success" : "danger"}>{c.status}</StatusPill>
                      </TableCell>
                      <TableCell className="tabular-nums">{c.latency_ms.toFixed(1)} ms</TableCell>
                      <TableCell className="text-sm text-muted-foreground">{c.details || "—"}</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </div>
          )}
        </CardContent>
      </Card>

      {errors.isLoading ? (
        <Loading />
      ) : errors.error ? (
        <ErrorBox error={errors.error} />
      ) : errors.data ? (
        <>
          <div className="grid gap-4 md:grid-cols-3">
            <CountList title="Message errors" help="Messages by failed status." items={errors.data.status_errors ?? []} />
            <CountList title="Delivery errors" help="Delivery reports from the SMSC that were not 'delivered'." items={errors.data.dlr_errors ?? []} />
            <CountList title="PoR errors" help="PoR status codes other than OK." items={errors.data.por_errors ?? []} />
          </div>
          <Card>
            <CardHeader>
              <CardTitle className="text-base">Campaigns with failed cards</CardTitle>
            </CardHeader>
            <CardContent>
              {(errors.data.campaign_errors ?? []).length === 0 ? (
                <Notice>No campaign has failed cards.</Notice>
              ) : (
                <ul className="space-y-1 text-sm">
                  {errors.data.campaign_errors.map((c) => (
                    <li key={c.campaign_id} className="flex justify-between gap-4">
                      <Link href={`/campaigns/view/?id=${c.campaign_id}`} className="text-primary hover:underline">
                        {c.campaign_name}
                      </Link>
                      <span className="tabular-nums">{c.failed_count} failed</span>
                    </li>
                  ))}
                </ul>
              )}
            </CardContent>
          </Card>
        </>
      ) : null}
    </div>
  )
}
