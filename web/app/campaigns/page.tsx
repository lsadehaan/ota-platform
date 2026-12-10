"use client"

import React, { useState } from "react"
import Link from "next/link"
import { useRouter } from "next/navigation"
import { useQuery } from "@tanstack/react-query"
import { Plus, Search } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Progress } from "@/components/ui/progress"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { ErrorBox, NativeSelect, PageHeader, Pager, StatusPill } from "@/components/common"
import { campaignsAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { CAMPAIGN_STATUS_LABEL, campaignTone, formatDateTime, isCampaignActive } from "@/lib/format"
import type { CampaignStatus } from "@/lib/types"

export default function CampaignsPage() {
  const router = useRouter()
  const { can } = useAuth()
  const [status, setStatus] = useState("")
  const [search, setSearch] = useState("")
  const [page, setPage] = useState(1)

  const q = useQuery({
    queryKey: ["campaigns", { status, search, page }],
    queryFn: () => campaignsAPI.list({ status, search, page, page_size: 20 }),
    refetchInterval: (query) => (query.state.data?.data.some((c) => isCampaignActive(c.status)) ? 2000 : 10000),
  })

  return (
    <div>
      <PageHeader
        title="Campaigns"
        description="A campaign sends the same commands to a set of cards and tracks each card's answer."
        actions={
          can("operate") && (
            <Button asChild>
              <Link href="/campaigns/new/">
                <Plus className="mr-2 h-4 w-4" /> New campaign
              </Link>
            </Button>
          )
        }
      />
      <div className="mb-4 flex flex-wrap gap-2">
        <div className="relative w-72">
          <Search className="absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" aria-hidden />
          <Input
            aria-label="Search campaigns by name"
            placeholder="Search by name"
            className="pl-9"
            value={search}
            onChange={(e) => {
              setSearch(e.target.value)
              setPage(1)
            }}
          />
        </div>
        <NativeSelect
          aria-label="Filter by status"
          className="w-56"
          value={status}
          onChange={(e) => {
            setStatus(e.target.value)
            setPage(1)
          }}
        >
          <option value="">All statuses</option>
          {Object.entries(CAMPAIGN_STATUS_LABEL).map(([k, v]) => (
            <option key={k} value={k}>
              {v}
            </option>
          ))}
        </NativeSelect>
      </div>
      <ErrorBox error={q.error} className="mb-4" />
      <div className="rounded-md border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Name</TableHead>
              <TableHead>Status</TableHead>
              <TableHead className="w-56">Progress</TableHead>
              <TableHead>Cards</TableHead>
              <TableHead>Created</TableHead>
              <TableHead>By</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {q.isLoading ? (
              <TableRow>
                <TableCell colSpan={6} className="text-muted-foreground">
                  Loading
                </TableCell>
              </TableRow>
            ) : (q.data?.data.length ?? 0) === 0 ? (
              <TableRow>
                <TableCell colSpan={6} className="text-muted-foreground">
                  No campaigns.
                </TableCell>
              </TableRow>
            ) : (
              q.data!.data.map((c) => (
                <TableRow key={c.id} className="cursor-pointer" onClick={() => router.push(`/campaigns/view/?id=${c.id}`)}>
                  <TableCell>
                    <Link href={`/campaigns/view/?id=${c.id}`} className="font-medium hover:underline" onClick={(e) => e.stopPropagation()}>
                      {c.name}
                    </Link>
                    {c.summary && <p className="text-xs text-muted-foreground">{c.summary}</p>}
                  </TableCell>
                  <TableCell>
                    <StatusPill tone={campaignTone(c.status)}>{CAMPAIGN_STATUS_LABEL[c.status as CampaignStatus] ?? c.status}</StatusPill>
                  </TableCell>
                  <TableCell>
                    <div className="flex items-center gap-2">
                      <Progress value={c.stats?.progress_percent ?? 0} className="h-2" aria-label="Progress" />
                      <span className="w-10 text-right text-xs tabular-nums">{Math.round(c.stats?.progress_percent ?? 0)}%</span>
                    </div>
                  </TableCell>
                  <TableCell className="text-sm tabular-nums">
                    {c.stats?.completed ?? 0}/{c.stats?.total ?? 0}
                    {(c.stats?.failed ?? 0) > 0 && <span className="ml-1 text-destructive">({c.stats.failed} failed)</span>}
                    {(c.stats?.unknown ?? 0) > 0 && <span className="ml-1 text-amber-700">({c.stats.unknown} unknown)</span>}
                  </TableCell>
                  <TableCell className="text-sm">{formatDateTime(c.created_at)}</TableCell>
                  <TableCell className="text-sm">{c.created_by || "—"}</TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>
      {q.data && (
        <div className="mt-3">
          <Pager page={q.data.page} totalPages={q.data.total_pages} total={q.data.total} onChange={setPage} />
        </div>
      )}
    </div>
  )
}
