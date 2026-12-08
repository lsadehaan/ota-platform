"use client"

import React, { useState } from "react"
import Link from "next/link"
import { useQuery } from "@tanstack/react-query"
import { Search } from "lucide-react"
import { Input } from "@/components/ui/input"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { ErrorBox, Pager, StatusPill } from "@/components/common"
import { cardsAPI } from "@/lib/api"
import type { Card } from "@/lib/types"

/** Card table with search and checkboxes. Keeps the chosen cards (not only ids) so a review can show them. */
export function CardPicker({
  profileId,
  selected,
  onChange,
}: {
  profileId?: string
  selected: Map<string, Card>
  onChange: (next: Map<string, Card>) => void
}) {
  const [q, setQ] = useState("")
  const [page, setPage] = useState(1)
  const query = useQuery({
    queryKey: ["cards", "picker", { q, page, profileId }],
    queryFn: () => cardsAPI.list({ q, page, page_size: 50, profile_id: profileId }),
    refetchInterval: 5000,
  })
  const cards = query.data?.data ?? []
  const allOnPage = cards.length > 0 && cards.every((c) => selected.has(c.id))

  function toggle(c: Card) {
    const next = new Map(selected)
    if (next.has(c.id)) next.delete(c.id)
    else next.set(c.id, c)
    onChange(next)
  }

  function togglePage() {
    const next = new Map(selected)
    if (allOnPage) cards.forEach((c) => next.delete(c.id))
    else cards.forEach((c) => next.set(c.id, c))
    onChange(next)
  }

  return (
    <div className="space-y-3">
      <div className="relative max-w-sm">
        <Search className="absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" aria-hidden />
        <Input
          aria-label="Search cards by ICCID, IMSI or MSISDN"
          placeholder="Search ICCID, IMSI or MSISDN"
          className="pl-9"
          value={q}
          onChange={(e) => {
            setQ(e.target.value)
            setPage(1)
          }}
        />
      </div>
      <ErrorBox error={query.error} />
      <div className="rounded-md border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead className="w-10">
                <input
                  type="checkbox"
                  aria-label="Select all cards on this page"
                  checked={allOnPage}
                  onChange={togglePage}
                  className="h-4 w-4"
                />
              </TableHead>
              <TableHead>ICCID</TableHead>
              <TableHead>IMSI</TableHead>
              <TableHead>MSISDN</TableHead>
              <TableHead>Status</TableHead>
              <TableHead>Now</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {query.isLoading ? (
              <TableRow>
                <TableCell colSpan={6} className="text-muted-foreground">
                  Loading
                </TableCell>
              </TableRow>
            ) : cards.length === 0 ? (
              <TableRow>
                <TableCell colSpan={6} className="text-muted-foreground">
                  No cards{profileId ? " with this profile" : ""}.{" "}
                  <Link href="/cards/new/" className="text-primary underline-offset-4 hover:underline">
                    Register a card
                  </Link>
                </TableCell>
              </TableRow>
            ) : (
              cards.map((c) => (
                <TableRow key={c.id} className="cursor-pointer" onClick={() => toggle(c)}>
                  <TableCell onClick={(e) => e.stopPropagation()}>
                    <input
                      type="checkbox"
                      className="h-4 w-4"
                      aria-label={`Select card ${c.iccid}`}
                      checked={selected.has(c.id)}
                      onChange={() => toggle(c)}
                    />
                  </TableCell>
                  <TableCell className="font-mono text-xs">{c.iccid}</TableCell>
                  <TableCell className="font-mono text-xs">{c.imsi}</TableCell>
                  <TableCell className="font-mono text-xs">{c.msisdn}</TableCell>
                  <TableCell>{c.status}</TableCell>
                  <TableCell>
                    {c.busy_campaign_id ? (
                      <StatusPill tone="warning">busy — will queue</StatusPill>
                    ) : (
                      <span className="text-xs text-muted-foreground">free</span>
                    )}
                  </TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>
      {query.data && (
        <Pager page={query.data.page} totalPages={query.data.total_pages} total={query.data.total} onChange={setPage} />
      )}
      <p className="text-sm">
        <span className="font-medium">{selected.size}</span> card{selected.size === 1 ? "" : "s"} chosen
      </p>
    </div>
  )
}
