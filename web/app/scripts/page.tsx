"use client"

import React from "react"
import Link from "next/link"
import { useRouter } from "next/navigation"
import { useQuery } from "@tanstack/react-query"
import { Plus } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { ErrorBox, PageHeader } from "@/components/common"
import { scriptsAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { formatDateTime } from "@/lib/format"

export default function ScriptsPage() {
  const router = useRouter()
  const { can } = useAuth()
  const q = useQuery({ queryKey: ["scripts"], queryFn: scriptsAPI.list })
  return (
    <div>
      <PageHeader
        title="Scripts"
        description="Saved APDU command lists for raw-command campaigns."
        actions={
          can("operate") && (
            <Button asChild>
              <Link href="/scripts/new/">
                <Plus className="mr-2 h-4 w-4" /> New script
              </Link>
            </Button>
          )
        }
      />
      <ErrorBox error={q.error} className="mb-4" />
      <div className="rounded-md border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Name</TableHead>
              <TableHead>TAR</TableHead>
              <TableHead>Commands</TableHead>
              <TableHead>Changed</TableHead>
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
                  No scripts.
                </TableCell>
              </TableRow>
            ) : (
              q.data!.data.map((s) => (
                <TableRow key={s.id} className="cursor-pointer" onClick={() => router.push(`/scripts/view/?id=${s.id}`)}>
                  <TableCell>
                    <Link href={`/scripts/view/?id=${s.id}`} className="font-medium hover:underline" onClick={(e) => e.stopPropagation()}>
                      {s.name}
                    </Link>
                    {s.description && <p className="text-xs text-muted-foreground">{s.description}</p>}
                  </TableCell>
                  <TableCell className="font-mono text-xs">{s.target_tar}</TableCell>
                  <TableCell className="tabular-nums">{s.command_count}</TableCell>
                  <TableCell className="text-sm">{formatDateTime(s.updated_at)}</TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>
    </div>
  )
}
