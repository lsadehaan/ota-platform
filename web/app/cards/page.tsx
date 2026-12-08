"use client"

import React, { Suspense, useState } from "react"
import Link from "next/link"
import { useRouter, useSearchParams } from "next/navigation"
import { useMutation, useQuery } from "@tanstack/react-query"
import { Download, FolderTree, Plus, Search, Upload } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { ErrorBox, Loading, NativeSelect, PageHeader, Pager, StatusPill } from "@/components/common"
import { cardsAPI, profilesAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"

function CardsList() {
  const router = useRouter()
  const params = useSearchParams()
  const { can } = useAuth()
  const [q, setQ] = useState("")
  const [profileId, setProfileId] = useState(params.get("profile_id") ?? "")
  const [status, setStatus] = useState("")
  const [page, setPage] = useState(1)

  const profiles = useQuery({ queryKey: ["profiles", "all"], queryFn: () => profilesAPI.list() })
  const cards = useQuery({
    queryKey: ["cards", { q, profileId, status, page }],
    queryFn: () => cardsAPI.list({ q, profile_id: profileId, status, page, page_size: 50 }),
    refetchInterval: 5000,
  })
  const exportCSV = useMutation({ mutationFn: cardsAPI.export })

  return (
    <div>
      <PageHeader
        title="Cards"
        description="SIM cards known to the engine, with the keys used to reach them."
        actions={
          <>
            <Button variant="outline" asChild>
              <Link href="/cards/groups/">
                <FolderTree className="mr-2 h-4 w-4" /> Groups
              </Link>
            </Button>
            <Button variant="outline" onClick={() => exportCSV.mutate()} disabled={exportCSV.isPending}>
              <Download className="mr-2 h-4 w-4" /> Export CSV
            </Button>
            {can("operate") && (
              <>
                <Button variant="outline" asChild>
                  <Link href="/cards/import/">
                    <Upload className="mr-2 h-4 w-4" /> Import CSV
                  </Link>
                </Button>
                <Button asChild>
                  <Link href="/cards/new/">
                    <Plus className="mr-2 h-4 w-4" /> Register a card
                  </Link>
                </Button>
              </>
            )}
          </>
        }
      />
      <div className="mb-4 flex flex-wrap gap-2">
        <div className="relative w-80">
          <Search className="absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" aria-hidden />
          <Input
            aria-label="Search by ICCID, IMSI or MSISDN"
            placeholder="Search ICCID, IMSI or MSISDN"
            className="pl-9"
            value={q}
            onChange={(e) => {
              setQ(e.target.value)
              setPage(1)
            }}
          />
        </div>
        <NativeSelect
          aria-label="Filter by profile"
          className="w-56"
          value={profileId}
          onChange={(e) => {
            setProfileId(e.target.value)
            setPage(1)
          }}
        >
          <option value="">All profiles</option>
          {profiles.data?.data.map((p) => (
            <option key={p.id} value={p.id}>
              {p.name}
            </option>
          ))}
        </NativeSelect>
        <NativeSelect
          aria-label="Filter by status"
          className="w-40"
          value={status}
          onChange={(e) => {
            setStatus(e.target.value)
            setPage(1)
          }}
        >
          <option value="">All statuses</option>
          <option value="active">active</option>
          <option value="inactive">inactive</option>
          <option value="blocked">blocked</option>
        </NativeSelect>
      </div>
      <ErrorBox error={cards.error ?? exportCSV.error} className="mb-4" />
      <div className="rounded-md border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>ICCID</TableHead>
              <TableHead>IMSI</TableHead>
              <TableHead>MSISDN</TableHead>
              <TableHead>Profile</TableHead>
              <TableHead>Status</TableHead>
              <TableHead>Now</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {cards.isLoading ? (
              <TableRow>
                <TableCell colSpan={6} className="text-muted-foreground">
                  Loading
                </TableCell>
              </TableRow>
            ) : (cards.data?.data.length ?? 0) === 0 ? (
              <TableRow>
                <TableCell colSpan={6} className="text-muted-foreground">
                  No cards found.
                </TableCell>
              </TableRow>
            ) : (
              cards.data!.data.map((c) => (
                <TableRow key={c.id} className="cursor-pointer" onClick={() => router.push(`/cards/view/?id=${c.id}`)}>
                  <TableCell>
                    <Link href={`/cards/view/?id=${c.id}`} className="font-mono text-xs hover:underline" onClick={(e) => e.stopPropagation()}>
                      {c.iccid}
                    </Link>
                  </TableCell>
                  <TableCell className="font-mono text-xs">{c.imsi}</TableCell>
                  <TableCell className="font-mono text-xs">{c.msisdn}</TableCell>
                  <TableCell className="text-sm">{c.profile_name}</TableCell>
                  <TableCell className="text-sm">{c.status}</TableCell>
                  <TableCell>
                    {c.busy_campaign_id ? (
                      <Link href={`/campaigns/view/?id=${c.busy_campaign_id}`} onClick={(e) => e.stopPropagation()}>
                        <StatusPill tone="info">in a campaign</StatusPill>
                      </Link>
                    ) : (
                      <span className="text-xs text-muted-foreground">idle</span>
                    )}
                  </TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>
      {cards.data && (
        <div className="mt-3">
          <Pager page={cards.data.page} totalPages={cards.data.total_pages} total={cards.data.total} onChange={setPage} />
        </div>
      )}
    </div>
  )
}

export default function CardsPage() {
  return (
    <Suspense fallback={<Loading />}>
      <CardsList />
    </Suspense>
  )
}
