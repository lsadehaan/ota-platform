"use client"

import React, { Suspense, useState } from "react"
import { useRouter, useSearchParams } from "next/navigation"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Trash2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { BackLink, DefinitionList, ErrorBox, Hex, Loading, Notice, PageHeader } from "@/components/common"
import { capsAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { formatDateTime } from "@/lib/format"

const TYPE_LABEL: Record<string, string> = {
  INSTALL_FOR_LOAD: "INSTALL [for load]",
  LOAD_BLOCK: "LOAD block",
  LOAD_BLOCK_LAST: "LOAD, last block",
  DELETE: "DELETE (package and applets)",
}

function CapView({ id }: { id: string }) {
  const router = useRouter()
  const qc = useQueryClient()
  const { can } = useAuth()
  const [blockSize, setBlockSize] = useState("216")
  const block = /^\d+$/.test(blockSize) && +blockSize >= 16 && +blockSize <= 255 ? +blockSize : undefined

  const q = useQuery({ queryKey: ["cap", id], queryFn: () => capsAPI.get(id) })
  const preview = useQuery({
    queryKey: ["cap", id, "preview", block],
    queryFn: () => capsAPI.preview(id, block),
    enabled: block !== undefined,
  })
  const del = useMutation({
    mutationFn: () => capsAPI.delete(id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["caps"] })
      router.push("/caps/")
    },
  })

  if (q.isLoading) return <Loading />
  if (q.error) return <ErrorBox error={q.error} />
  const c = q.data!
  const sections = Object.entries(c.sections ?? {}).sort((a, b) => a[0].localeCompare(b[0]))

  return (
    <div className="max-w-4xl space-y-6">
      <PageHeader
        back={<BackLink href="/caps/">CAP files</BackLink>}
        title={c.filename}
        actions={
          can("operate") && (
            <Button
              variant="outline"
              disabled={del.isPending}
              onClick={() => {
                if (window.confirm(`Delete ${c.filename}?`)) del.mutate()
              }}
            >
              <Trash2 className="mr-2 h-4 w-4" /> Delete
            </Button>
          )
        }
      />
      <ErrorBox error={del.error} />
      <Card>
        <CardContent className="pt-6">
          <DefinitionList
            items={[
              ["Package AID", <span key="a" className="font-mono text-sm">{c.aid}</span>],
              ["Size", `${c.file_size.toLocaleString()} bytes`],
              ["SHA-256", <span key="h" className="break-all font-mono text-xs">{c.sha256_hash}</span>],
              ["Uploaded", `${formatDateTime(c.created_at)}${c.uploaded_by ? ` by ${c.uploaded_by}` : ""}`],
            ]}
          />
        </CardContent>
      </Card>
      {sections.length > 0 && (
        <Card>
          <CardHeader>
            <CardTitle className="text-base">Components</CardTitle>
          </CardHeader>
          <CardContent>
            <ul className="grid gap-1 text-sm sm:grid-cols-2">
              {sections.map(([name, size]) => (
                <li key={name} className="flex justify-between gap-4 rounded border px-3 py-1">
                  <span>{name}</span>
                  <span className="tabular-nums text-muted-foreground">{size} bytes</span>
                </li>
              ))}
            </ul>
          </CardContent>
        </Card>
      )}
      <Card>
        <CardHeader>
          <CardTitle className="text-base">Load commands</CardTitle>
          <CardDescription>The GlobalPlatform APDUs that would load this package. For inspection; not sent anywhere.</CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="block">Block size (bytes)</Label>
            <Input id="block" inputMode="numeric" className="w-24" value={blockSize} onChange={(e) => setBlockSize(e.target.value)} />
            {block === undefined && <p className="text-xs text-destructive">Enter 16 to 255.</p>}
          </div>
          {preview.isLoading && block !== undefined ? (
            <Loading />
          ) : preview.error ? (
            <ErrorBox error={preview.error} />
          ) : preview.data ? (
            <>
              <p className="text-sm text-muted-foreground">{preview.data.total_apdus} APDUs</p>
              <ol className="space-y-2">
                {preview.data.apdus.map((a, i) => (
                  <li key={i} className="space-y-1">
                    <p className="text-xs text-muted-foreground">
                      {i + 1}. {TYPE_LABEL[a.type] ?? a.type}
                    </p>
                    <Hex value={a.apdu} />
                  </li>
                ))}
              </ol>
            </>
          ) : null}
        </CardContent>
      </Card>
    </div>
  )
}

function Inner() {
  const id = useSearchParams().get("id")
  if (!id) return <Notice>No CAP file chosen.</Notice>
  return <CapView id={id} />
}

export default function CapViewPage() {
  return (
    <Suspense fallback={<Loading />}>
      <Inner />
    </Suspense>
  )
}
