"use client"

import React, { useRef } from "react"
import Link from "next/link"
import { useRouter } from "next/navigation"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Upload } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { ErrorBox, PageHeader } from "@/components/common"
import { capsAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { formatDateTime } from "@/lib/format"

export default function CapsPage() {
  const router = useRouter()
  const qc = useQueryClient()
  const { can } = useAuth()
  const input = useRef<HTMLInputElement>(null)
  const q = useQuery({ queryKey: ["caps"], queryFn: capsAPI.list })
  const upload = useMutation({
    mutationFn: (f: File) => capsAPI.upload(f),
    onSuccess: (c) => {
      qc.invalidateQueries({ queryKey: ["caps"] })
      router.push(`/caps/view/?id=${c.id}`)
    },
  })

  return (
    <div>
      <PageHeader
        title="CAP files"
        description="Java Card applet packages. Installing applets over the air (RAM) is planned; for now the files can be stored and inspected."
        actions={
          can("operate") && (
            <>
              <input
                ref={input}
                type="file"
                accept=".cap"
                className="sr-only"
                aria-label="CAP file to upload"
                onChange={(e) => {
                  const f = e.target.files?.[0]
                  if (f) upload.mutate(f)
                  e.target.value = ""
                }}
              />
              <Button onClick={() => input.current?.click()} disabled={upload.isPending}>
                <Upload className="mr-2 h-4 w-4" /> {upload.isPending ? "Uploading" : "Upload CAP file"}
              </Button>
            </>
          )
        }
      />
      <ErrorBox error={q.error ?? upload.error} className="mb-4" />
      <div className="rounded-md border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>File</TableHead>
              <TableHead>Package AID</TableHead>
              <TableHead>Size</TableHead>
              <TableHead>Uploaded</TableHead>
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
                  No CAP files.
                </TableCell>
              </TableRow>
            ) : (
              q.data!.data.map((c) => (
                <TableRow key={c.id} className="cursor-pointer" onClick={() => router.push(`/caps/view/?id=${c.id}`)}>
                  <TableCell>
                    <Link href={`/caps/view/?id=${c.id}`} className="font-medium hover:underline" onClick={(e) => e.stopPropagation()}>
                      {c.filename}
                    </Link>
                  </TableCell>
                  <TableCell className="font-mono text-xs">{c.aid}</TableCell>
                  <TableCell className="tabular-nums">{c.file_size.toLocaleString()} bytes</TableCell>
                  <TableCell className="text-sm">{formatDateTime(c.created_at)}</TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>
    </div>
  )
}
