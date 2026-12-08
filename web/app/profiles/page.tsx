"use client"

import React, { useState } from "react"
import Link from "next/link"
import { useRouter } from "next/navigation"
import { useQuery } from "@tanstack/react-query"
import { Plus, Search } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { ErrorBox, PageHeader } from "@/components/common"
import { profilesAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"

export default function ProfilesPage() {
  const router = useRouter()
  const { can } = useAuth()
  const [search, setSearch] = useState("")
  const q = useQuery({ queryKey: ["profiles", { search }], queryFn: () => profilesAPI.list({ search }) })

  return (
    <div>
      <PageHeader
        title="Profiles"
        description="A profile describes a card type: how its SMS are framed and which applications (TARs) it has, with their security settings."
        actions={
          can("admin") && (
            <Button asChild>
              <Link href="/profiles/new/">
                <Plus className="mr-2 h-4 w-4" /> New profile
              </Link>
            </Button>
          )
        }
      />
      <div className="relative mb-4 w-72">
        <Search className="absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" aria-hidden />
        <Input aria-label="Search profiles" placeholder="Search by name" className="pl-9" value={search} onChange={(e) => setSearch(e.target.value)} />
      </div>
      <ErrorBox error={q.error} className="mb-4" />
      <div className="rounded-md border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Name</TableHead>
              <TableHead>Applications (TAR)</TableHead>
              <TableHead>Cards</TableHead>
              <TableHead>PID / DCS</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {q.isLoading ? (
              <TableRow>
                <TableCell colSpan={4} className="text-muted-foreground">
                  Loading
                </TableCell>
              </TableRow>
            ) : (q.data?.data.length ?? 0) === 0 ? (
              <TableRow>
                <TableCell colSpan={4} className="text-muted-foreground">
                  No profiles yet. {can("admin") ? "Create one, or use a preset while registering a card." : ""}
                </TableCell>
              </TableRow>
            ) : (
              q.data!.data.map((p) => (
                <TableRow key={p.id} className="cursor-pointer" onClick={() => router.push(`/profiles/view/?id=${p.id}`)}>
                  <TableCell>
                    <Link href={`/profiles/view/?id=${p.id}`} className="font-medium hover:underline" onClick={(e) => e.stopPropagation()}>
                      {p.name}
                    </Link>
                  </TableCell>
                  <TableCell className="text-sm">
                    {(p.applications ?? []).length === 0
                      ? "—"
                      : p.applications.map((a) => (
                          <span key={a.id} className="mr-3 inline-block">
                            {a.name} <code className="font-mono text-xs text-muted-foreground">{a.tar}</code>
                          </span>
                        ))}
                  </TableCell>
                  <TableCell className="tabular-nums">{p.card_count}</TableCell>
                  <TableCell className="text-sm tabular-nums">
                    {p.pid} / {p.dcs}
                  </TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>
    </div>
  )
}
