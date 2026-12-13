"use client"

import React, { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Upload } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { DefinitionList, ErrorBox, Help, NativeSelect, PageHeader, Pager, StatusPill } from "@/components/common"
import { RequirePermission } from "@/components/require-permission"
import { ApiError, keyImportsAPI, keystoreAPI } from "@/lib/api"
import { formatDateTime } from "@/lib/format"
import type { KeyFileImport, KeyFileIssue } from "@/lib/types"

type Problem = { line?: number; iccid?: string; kvn?: number; kid?: number; field?: string; message: string }

function KeyStoreStatus() {
  const st = useQuery({ queryKey: ["keystore"], queryFn: keystoreAPI.status })
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">Key store</CardTitle>
        <CardDescription>Card keys are kept wrapped under the master key. Values are never shown; keys are listed by check value (KCV).</CardDescription>
      </CardHeader>
      <CardContent>
        <ErrorBox error={st.error} />
        {st.data && (
          <DefinitionList
            items={[
              ["Backend", st.data.backend === "software" ? "Software (master key from the engine's settings)" : st.data.backend],
              ["Master key", <span key="m" className="font-mono text-xs">{st.data.master_key_id}</span>],
              ["Cards with keys", st.data.cards.toLocaleString()],
              ["Keys", st.data.keys.toLocaleString()],
              ["Imports", st.data.imports.toLocaleString()],
              ["Last import", formatDateTime(st.data.last_import_at)],
            ]}
          />
        )}
      </CardContent>
    </Card>
  )
}

function Problems({ items, total }: { items: Problem[]; total: number }) {
  return (
    <div className="space-y-2">
      <p className="text-sm font-medium">
        {total} problem{total === 1 ? "" : "s"}
        {items.length < total ? `; the first ${items.length} are listed` : ""}. Nothing was stored.
      </p>
      <div className="max-h-72 overflow-auto rounded-md border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead className="w-16">Line</TableHead>
              <TableHead>ICCID</TableHead>
              <TableHead>Key</TableHead>
              <TableHead>Problem</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {items.map((p, i) => (
              <TableRow key={i}>
                <TableCell className="tabular-nums">{p.line || "—"}</TableCell>
                <TableCell className="font-mono text-xs">{p.iccid || "—"}</TableCell>
                <TableCell className="text-xs">{p.kvn ? `KVN ${p.kvn}${p.kid ? ` KID ${p.kid}` : ""}` : p.field || "—"}</TableCell>
                <TableCell className="text-sm">{p.message}</TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </div>
    </div>
  )
}

function Warnings({ items }: { items: KeyFileIssue[] }) {
  if (items.length === 0) return null
  return (
    <details className="rounded-md border p-3 text-sm">
      <summary className="cursor-pointer">
        {items.length} warning{items.length === 1 ? "" : "s"} in the file
      </summary>
      <ul className="mt-2 space-y-1 text-xs">
        {items.map((w, i) => (
          <li key={i}>
            {w.line ? `Line ${w.line}: ` : ""}
            {w.message}
          </li>
        ))}
      </ul>
    </details>
  )
}

function LoadFile() {
  const qc = useQueryClient()
  const [file, setFile] = useState<File | null>(null)
  const [mode, setMode] = useState<"insert-only" | "upsert">("insert-only")
  const [algorithm, setAlgorithm] = useState("")
  const [transportKey, setTransportKey] = useState("")
  const [checked, setChecked] = useState<KeyFileImport | null>(null)
  const [loaded, setLoaded] = useState<KeyFileImport | null>(null)
  const run = useMutation({
    mutationFn: (dryRun: boolean) => keyImportsAPI.uploadFile({ file: file!, mode, dryRun, algorithm, transportKey: transportKey.trim() }),
    onSuccess: (res, dryRun) => {
      if (dryRun) {
        setChecked(res)
        setLoaded(null)
        return
      }
      setLoaded(res)
      setChecked(null)
      setTransportKey("")
      qc.invalidateQueries({ queryKey: ["key-imports"] })
      qc.invalidateQueries({ queryKey: ["keystore"] })
    },
  })
  const reset = () => {
    setChecked(null)
    setLoaded(null)
    run.reset()
  }
  const rejected = run.error instanceof ApiError && run.error.status === 422 ? run.error.body : null
  const details = (rejected?.details as Problem[] | undefined) ?? []

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">Load a key file</CardTitle>
        <CardDescription>
          The card vendor&apos;s perso or key file as it is (.out, CSV, or a key file with a KVN column). The OTA keys go to the key store: KIc, KID
          and KIK of each key set, and the SCP81 PSK and DEK. Ki, OPc and PIN codes in the file are not kept. The cards must exist already.
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        <div className="grid gap-4 md:grid-cols-2">
          <div className="space-y-1.5">
            <Label htmlFor="key-file">File</Label>
            <Input
              id="key-file"
              type="file"
              onChange={(e) => {
                setFile(e.target.files?.[0] ?? null)
                reset()
              }}
            />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="key-mode">Keys the card already has</Label>
            <NativeSelect
              id="key-mode"
              value={mode}
              onChange={(e) => {
                setMode(e.target.value as "insert-only" | "upsert")
                reset()
              }}
            >
              <option value="insert-only">Refuse the file</option>
              <option value="upsert">Replace them</option>
            </NativeSelect>
            <Help>Refusing is safer: a file sent twice, or for the wrong cards, changes nothing.</Help>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="key-alg">Algorithm when the file does not say</Label>
            <NativeSelect
              id="key-alg"
              value={algorithm}
              onChange={(e) => {
                setAlgorithm(e.target.value)
                reset()
              }}
            >
              <option value="">The file gives it</option>
              <option value="aes">AES</option>
              <option value="des">DES or triple DES</option>
            </NativeSelect>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="key-tk">Transport key</Label>
            <Input
              id="key-tk"
              type="password"
              autoComplete="off"
              className="font-mono"
              placeholder="only for encrypted files"
              value={transportKey}
              onChange={(e) => {
                setTransportKey(e.target.value)
                reset()
              }}
            />
            <Help>
              As agreed with the vendor, e.g. <span className="font-mono">key=… alg=aes mode=cbc</span>. Used for this file only; it is not stored or
              recorded.
            </Help>
          </div>
        </div>

        <div className="flex flex-wrap gap-2">
          <Button variant="outline" disabled={!file || run.isPending} onClick={() => run.mutate(true)}>
            Check the file
          </Button>
          <Button disabled={!checked || run.isPending} onClick={() => run.mutate(false)}>
            <Upload className="mr-2 h-4 w-4" /> Load the keys
          </Button>
        </div>
        {!checked && !loaded && file && <Help>Check the file first; loading is possible once the check found no problem.</Help>}

        {rejected ? (
          <>
            <ErrorBox error={run.error} />
            <Problems items={details} total={(rejected.error_count as number) ?? details.length} />
          </>
        ) : (
          <ErrorBox error={run.error} />
        )}

        {(checked || loaded) && (
          <div className="space-y-3 rounded-md border p-4">
            <div className="flex items-center gap-2">
              <StatusPill tone={loaded ? "success" : "info"}>{loaded ? "Loaded" : "Checked: ready to load"}</StatusPill>
              <span className="text-sm">{(loaded ?? checked)!.file.name}</span>
            </div>
            <DefinitionList
              items={[
                ["Format", (loaded ?? checked)!.file.format],
                ["Cards", (loaded ?? checked)!.result.cards.toLocaleString()],
                ["Key sets", (loaded ?? checked)!.file.key_sets.toLocaleString()],
                [
                  "Keys",
                  `${(loaded ?? checked)!.result.keys.toLocaleString()} (${(loaded ?? checked)!.result.inserted} new, ${(loaded ?? checked)!.result.updated} replaced)`,
                ],
                ["Not kept", (loaded ?? checked)!.file.skipped.join(", ") || "—"],
              ]}
            />
            <Warnings items={(loaded ?? checked)!.file.warnings} />
          </div>
        )}
      </CardContent>
    </Card>
  )
}

function History() {
  const [page, setPage] = useState(1)
  const list = useQuery({ queryKey: ["key-imports", page], queryFn: () => keyImportsAPI.list({ page, page_size: 20 }) })
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">Loaded files</CardTitle>
      </CardHeader>
      <CardContent className="space-y-3">
        <ErrorBox error={list.error} />
        <div className="rounded-md border">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>When</TableHead>
                <TableHead>File or source</TableHead>
                <TableHead>Cards</TableHead>
                <TableHead>Keys</TableHead>
                <TableHead>Existing keys</TableHead>
                <TableHead>By</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {(list.data?.data ?? []).map((b) => (
                <TableRow key={b.id}>
                  <TableCell className="whitespace-nowrap text-sm">{formatDateTime(b.created_at)}</TableCell>
                  <TableCell className="text-sm">{b.source}</TableCell>
                  <TableCell className="tabular-nums">{b.cards.toLocaleString()}</TableCell>
                  <TableCell className="tabular-nums">{b.keys.toLocaleString()}</TableCell>
                  <TableCell className="text-sm">{b.mode === "upsert" ? "Replaced" : "Refused"}</TableCell>
                  <TableCell className="text-sm">{b.created_by || "—"}</TableCell>
                </TableRow>
              ))}
              {list.data && list.data.data.length === 0 && (
                <TableRow>
                  <TableCell colSpan={6} className="text-muted-foreground">
                    No keys loaded yet.
                  </TableCell>
                </TableRow>
              )}
            </TableBody>
          </Table>
        </div>
        {list.data && <Pager page={page} totalPages={list.data.total_pages} total={list.data.total} onChange={setPage} />}
      </CardContent>
    </Card>
  )
}

export default function KeyImportsPage() {
  return (
    <RequirePermission need="keys">
      <div className="space-y-6">
        <PageHeader title="Key imports" description="Card keys from the card vendor, loaded into the key store." />
        <div className="grid gap-6 xl:grid-cols-[2fr_1fr]">
          <LoadFile />
          <KeyStoreStatus />
        </div>
        <History />
      </div>
    </RequirePermission>
  )
}
