"use client"

import React, { useState } from "react"
import Link from "next/link"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { BackLink, DefinitionList, ErrorBox, PageHeader } from "@/components/common"
import { RequirePermission } from "@/components/require-permission"
import { cardsAPI } from "@/lib/api"
import type { CardImportResult } from "@/lib/types"

const COLUMNS = "iccid,imsi,msisdn,profile_name,kic,kid"

const cards = (n: number) => `${n.toLocaleString()} card${n === 1 ? "" : "s"}`

function Problems({ res }: { res: CardImportResult }) {
  if (res.details.length === 0) return null
  return (
    <div className="space-y-2">
      {res.details.length < res.errors && <p className="text-sm">The first {res.details.length} problems:</p>}
      <ul className="max-h-60 list-disc overflow-auto pl-5 text-sm text-destructive">
        {res.details.map((d, i) => (
          <li key={i}>{d}</li>
        ))}
      </ul>
    </div>
  )
}

function Warnings({ items }: { items: string[] }) {
  if (items.length === 0) return null
  return (
    <details className="rounded-md border p-3 text-sm">
      <summary className="cursor-pointer">
        {items.length} warning{items.length === 1 ? "" : "s"} in the file
      </summary>
      <ul className="mt-2 space-y-1 text-xs">
        {items.map((w, i) => (
          <li key={i}>{w}</li>
        ))}
      </ul>
    </details>
  )
}

function Preview({ res }: { res: CardImportResult }) {
  if (res.preview.length === 0) return null
  return (
    <div className="overflow-x-auto rounded-md border">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>Line</TableHead>
            <TableHead>ICCID</TableHead>
            <TableHead>IMSI</TableHead>
            <TableHead>MSISDN</TableHead>
            <TableHead>Profile</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {res.preview.map((r) => (
            <TableRow key={r.line}>
              <TableCell className="tabular-nums">{r.line}</TableCell>
              <TableCell className="font-mono text-xs">{r.iccid}</TableCell>
              <TableCell className="font-mono text-xs">{r.imsi}</TableCell>
              <TableCell className="font-mono text-xs">{r.msisdn}</TableCell>
              <TableCell className="text-sm">{r.profile_name}</TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  )
}

function ImportCards() {
  const qc = useQueryClient()
  const [file, setFile] = useState<File | null>(null)
  // The engine reads the file, for the check as for the import.
  const check = useMutation({ mutationFn: (f: File) => cardsAPI.import(f, true) })
  const upload = useMutation({
    mutationFn: (f: File) => cardsAPI.import(f, false),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["cards"] }),
  })

  function onFile(f: File | null) {
    setFile(f)
    check.reset()
    upload.reset()
    if (f) check.mutate(f)
  }

  const checked = check.data
  const done = upload.data

  return (
    <div className="max-w-5xl space-y-6">
      <PageHeader back={<BackLink href="/cards/">Cards</BackLink>} title="Import cards" description="Register many cards at once from a file." />
      <Card>
        <CardHeader>
          <CardTitle>Card file</CardTitle>
          <CardDescription>
            A CSV file with the columns <code className="font-mono">{COLUMNS}</code>, in any order. The profile is named, not its id. Keys are hex.
            Optional columns: <code className="font-mono">kek</code> and <code className="font-mono">kvn</code> (the card&apos;s key set, 1 to 15; 1
            when left out).
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="card-file">File</Label>
            <Input id="card-file" type="file" onChange={(e) => onFile(e.target.files?.[0] ?? null)} />
          </div>
          {check.isPending && <p className="text-sm">Checking the file.</p>}
          <ErrorBox error={check.error} />
        </CardContent>
      </Card>

      {checked && !done && (
        <Card>
          <CardHeader>
            <CardTitle>Check</CardTitle>
            <CardDescription>Nothing is stored yet. Cards with problems are left out of the import.</CardDescription>
          </CardHeader>
          <CardContent className="space-y-4">
            <DefinitionList
              items={[
                ["Cards in the file", checked.cards.toLocaleString()],
                ["New", checked.created.toLocaleString()],
                ["Already known", checked.skipped.toLocaleString()],
                ["With problems", checked.errors.toLocaleString()],
              ]}
            />
            <Problems res={checked} />
            <Warnings items={checked.warnings} />
            <Preview res={checked} />
          </CardContent>
        </Card>
      )}

      <ErrorBox error={upload.error} />
      {done && (
        <Card>
          <CardHeader>
            <CardTitle>Result</CardTitle>
          </CardHeader>
          <CardContent className="space-y-3">
            <DefinitionList
              items={[
                ["Registered", done.created.toLocaleString()],
                ["Skipped (already known)", done.skipped.toLocaleString()],
                ["Rejected", done.errors.toLocaleString()],
              ]}
            />
            <Problems res={done} />
            <Link href="/cards/" className="text-sm text-primary hover:underline">
              Back to the cards
            </Link>
          </CardContent>
        </Card>
      )}

      {file && checked && !done && (
        <Button onClick={() => upload.mutate(file)} disabled={upload.isPending || checked.created === 0}>
          {upload.isPending ? "Importing" : `Import ${cards(checked.created)}`}
        </Button>
      )}
    </div>
  )
}

export default function ImportPage() {
  return (
    <RequirePermission need="keys">
      <ImportCards />
    </RequirePermission>
  )
}
