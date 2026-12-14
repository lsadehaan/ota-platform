"use client"

import React, { useState } from "react"
import Link from "next/link"
import Papa from "papaparse"
import { useMutation } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { BackLink, DefinitionList, ErrorBox, Notice, PageHeader } from "@/components/common"
import { RequirePermission } from "@/components/require-permission"
import { cardsAPI } from "@/lib/api"
import { hexProblem, iccidProblem, imsiProblem, msisdnProblem } from "@/lib/format"

const COLUMNS = ["iccid", "imsi", "msisdn", "profile_name", "kic", "kid"]
const PREVIEW_ROWS = 20

interface Row {
  line: number
  data: Record<string, string>
  problems: string[]
}

function check(data: Record<string, string>): string[] {
  const p: string[] = []
  const add = (s: string | null) => s && p.push(s)
  add(iccidProblem((data.iccid ?? "").trim()))
  add(imsiProblem((data.imsi ?? "").trim()))
  add(msisdnProblem((data.msisdn ?? "").trim()))
  if (!(data.profile_name ?? "").trim()) p.push("The profile name is empty.")
  add(hexProblem(data.kic ?? "", { exactBytes: [8, 16, 24, 32], label: "KIc" }))
  add(hexProblem(data.kid ?? "", { exactBytes: [8, 16, 24, 32], label: "KID" }))
  return p
}

function ImportCards() {
  const [file, setFile] = useState<File | null>(null)
  const [rows, setRows] = useState<Row[]>([])
  const [missing, setMissing] = useState<string[]>([])
  const [parseError, setParseError] = useState<string | null>(null)

  const upload = useMutation({ mutationFn: (f: File) => cardsAPI.import(f) })

  function onFile(f: File | null) {
    setFile(f)
    setRows([])
    setMissing([])
    setParseError(null)
    upload.reset()
    if (!f) return
    Papa.parse<Record<string, string>>(f, {
      header: true,
      skipEmptyLines: true,
      transformHeader: (h) => h.trim().toLowerCase(),
      complete: (res) => {
        const fields = res.meta.fields ?? []
        setMissing(COLUMNS.filter((c) => !fields.includes(c)))
        setRows(res.data.map((d, i) => ({ line: i + 2, data: d, problems: check(d) })))
      },
      error: (err) => setParseError(err.message),
    })
  }

  const bad = rows.filter((r) => r.problems.length > 0)

  return (
    <div className="max-w-5xl space-y-6">
      <PageHeader back={<BackLink href="/cards/">Cards</BackLink>} title="Import cards" description="Register many cards at once from a CSV file." />
      <Card>
        <CardHeader>
          <CardTitle>CSV file</CardTitle>
          <CardDescription>
            A header line with the columns <code className="font-mono">{COLUMNS.join(",")}</code>. The profile is named, not its id. Keys are hex. Optional columns: <code className="font-mono">kek</code> and{" "}
            <code className="font-mono">kvn</code> (the card&apos;s key set, 1 to 15; 1 when left out).
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="csv">File</Label>
            <input
              id="csv"
              type="file"
              accept=".csv,text/csv"
              className="block text-sm file:mr-3 file:rounded-md file:border file:bg-transparent file:text-info file:border-line2 file:px-3 file:py-1.5 file:text-sm"
              onChange={(e) => onFile(e.target.files?.[0] ?? null)}
            />
          </div>
          <ErrorBox error={parseError} />
          {missing.length > 0 && <ErrorBox error={`The file lacks the column${missing.length > 1 ? "s" : ""}: ${missing.join(", ")}.`} />}
          {rows.length > 0 && (
            <p className="text-sm">
              {rows.length} row{rows.length === 1 ? "" : "s"} read.{" "}
              {bad.length > 0 ? (
                <span className="text-destructive">
                  {bad.length} with problems; the engine will skip or reject them.
                </span>
              ) : (
                "No problems found."
              )}
            </p>
          )}
        </CardContent>
      </Card>

      {rows.length > 0 && (
        <Card>
          <CardHeader>
            <CardTitle>Preview</CardTitle>
            <CardDescription>
              {bad.length > 0 ? `Rows with problems first, up to ${PREVIEW_ROWS}.` : `First ${Math.min(PREVIEW_ROWS, rows.length)} rows.`}
            </CardDescription>
          </CardHeader>
          <CardContent>
            <div className="overflow-x-auto rounded-md border">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Line</TableHead>
                    <TableHead>ICCID</TableHead>
                    <TableHead>IMSI</TableHead>
                    <TableHead>MSISDN</TableHead>
                    <TableHead>Profile</TableHead>
                    <TableHead>Problems</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {[...bad, ...rows.filter((r) => r.problems.length === 0)].slice(0, PREVIEW_ROWS).map((r) => (
                    <TableRow key={r.line}>
                      <TableCell className="tabular-nums">{r.line}</TableCell>
                      <TableCell className="font-mono text-xs">{r.data.iccid}</TableCell>
                      <TableCell className="font-mono text-xs">{r.data.imsi}</TableCell>
                      <TableCell className="font-mono text-xs">{r.data.msisdn}</TableCell>
                      <TableCell className="text-sm">{r.data.profile_name}</TableCell>
                      <TableCell className="text-xs text-destructive">{r.problems.join(" ")}</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </div>
          </CardContent>
        </Card>
      )}

      <ErrorBox error={upload.error} />
      {upload.data && (
        <Card>
          <CardHeader>
            <CardTitle>Result</CardTitle>
          </CardHeader>
          <CardContent className="space-y-3">
            <DefinitionList
              items={[
                ["Registered", upload.data.created],
                ["Skipped (already known)", upload.data.skipped],
                ["Rejected", upload.data.errors],
              ]}
            />
            {(upload.data.details?.length ?? 0) > 0 && (
              <ul className="max-h-60 list-disc overflow-auto pl-5 text-sm text-destructive">
                {upload.data.details!.map((d, i) => (
                  <li key={i}>{d}</li>
                ))}
              </ul>
            )}
            <Link href="/cards/" className="text-sm text-primary hover:underline">
              Back to the cards
            </Link>
          </CardContent>
        </Card>
      )}

      {file && !upload.data && (
        <div className="flex items-center gap-3">
          <Button onClick={() => upload.mutate(file)} disabled={upload.isPending || missing.length > 0 || rows.length === 0}>
            {upload.isPending ? "Importing" : `Import ${rows.length} card${rows.length === 1 ? "" : "s"}`}
          </Button>
          {missing.length > 0 && <Notice className="py-2">Fix the columns first.</Notice>}
        </div>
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
