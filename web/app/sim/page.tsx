"use client"

import React, { Suspense, useEffect, useRef, useState } from "react"
import Link from "next/link"
import { useRouter, useSearchParams } from "next/navigation"
import { useQuery } from "@tanstack/react-query"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { DefinitionList, ErrorBox, Help, Loading, NativeSelect, Notice, PageHeader } from "@/components/common"
import { cardsAPI } from "@/lib/api"
import { useConfig } from "@/lib/config"
import { formatClock, formatDateTime, normalizeHex } from "@/lib/format"
import { simViewAPI } from "@/lib/simview"
import { cn } from "@/lib/utils"
import type { SimFile } from "@/lib/types"

const HIGHLIGHT_MS = 10_000

interface Change {
  at: number
  prev: string
}

function bytesOf(hex: string): string[] {
  const h = normalizeHex(hex)
  const out: string[] = []
  for (let i = 0; i < h.length; i += 2) out.push(h.slice(i, i + 2))
  return out
}

function HexDiff({ hex, prev, fresh }: { hex: string; prev?: string; fresh: boolean }) {
  const now = bytesOf(hex)
  if (now.length === 0) return <span className="text-muted-foreground">empty</span>
  const before = prev ? bytesOf(prev) : []
  return (
    <code className="break-all font-mono text-xs leading-5">
      {now.map((b, i) => {
        const changed = fresh && prev !== undefined && before[i] !== b
        return (
          <React.Fragment key={i}>
            <span className={cn(changed && "rounded bg-amber-300 px-0.5 font-semibold text-amber-950")} title={changed ? `was ${before[i] ?? "absent"}` : undefined}>
              {b}
            </span>
            {i < now.length - 1 ? " " : ""}
          </React.Fragment>
        )
      })}
    </code>
  )
}

function Decoded({ file }: { file: SimFile }) {
  const d = file.decoded
  if (!d || (!d.summary && !d.fields)) return <span className="text-muted-foreground">—</span>
  return (
    <div className="space-y-1">
      {d.summary && <p className="text-sm">{d.summary}</p>}
      {d.fields && Object.keys(d.fields).length > 0 && (
        <details className="text-xs">
          <summary className="cursor-pointer text-muted-foreground">Fields</summary>
          <pre className="mt-1 overflow-x-auto rounded bg-muted p-2">{JSON.stringify(d.fields, null, 2)}</pre>
        </details>
      )}
    </div>
  )
}

function SimCardFiles({ base, cardId }: { base: string; cardId: string }) {
  const changes = useRef<Map<string, Change>>(new Map())
  const lastHex = useRef<Map<string, string>>(new Map())
  const [, setTick] = useState(0)

  const q = useQuery({
    queryKey: ["simview", "card", base, cardId],
    queryFn: () => simViewAPI.card(base, cardId),
    refetchInterval: 2000,
    retry: false,
  })

  // Reset the change memory when another card is shown.
  useEffect(() => {
    changes.current = new Map()
    lastHex.current = new Map()
  }, [cardId])

  useEffect(() => {
    if (!q.data) return
    let changed = false
    for (const f of q.data.files) {
      const hex = normalizeHex(f.hex ?? "")
      const before = lastHex.current.get(f.path)
      if (before !== undefined && before !== hex) {
        changes.current.set(f.path, { at: Date.now(), prev: before })
        changed = true
      }
      lastHex.current.set(f.path, hex)
    }
    if (changed) setTick((t) => t + 1)
  }, [q.data])

  // Re-render each second while a highlight is showing, so it ends on time.
  useEffect(() => {
    const t = setInterval(() => {
      const now = Date.now()
      if (Array.from(changes.current.values()).some((c) => now - c.at < HIGHLIGHT_MS + 1000)) setTick((x) => x + 1)
    }, 1000)
    return () => clearInterval(t)
  }, [])

  const engineCard = useQuery({
    queryKey: ["cards", "by-iccid", q.data?.iccid],
    queryFn: () => cardsAPI.list({ q: q.data!.iccid, page_size: 1 }),
    enabled: !!q.data?.iccid,
    staleTime: 60_000,
  })
  const engineId = engineCard.data?.data.find((c) => c.iccid === q.data?.iccid)?.id

  if (q.isLoading) return <Loading />
  if (q.error) return <ErrorBox error={q.error} />
  const card = q.data!
  const now = Date.now()

  return (
    <div className="space-y-6">
      <Card>
        <CardHeader>
          <CardTitle className="text-base">{card.label}</CardTitle>
          {card.description && <p className="text-sm text-muted-foreground">{card.description}</p>}
        </CardHeader>
        <CardContent>
          <DefinitionList
            items={[
              ["ICCID", <span key="i" className="font-mono">{card.iccid}</span>],
              ["IMSI", <span key="m" className="font-mono">{card.imsi}</span>],
              ["MSISDN", <span key="s" className="font-mono">{card.msisdn}</span>],
              ["Route", card.route || "—"],
              ["Last read", formatDateTime(card.updated_at)],
              [
                "In the engine",
                engineId ? (
                  <Link key="e" href={`/cards/view/?id=${engineId}`} className="text-primary hover:underline">
                    Open the card
                  </Link>
                ) : (
                  "Not registered"
                ),
              ],
            ]}
          />
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle className="text-base">Files</CardTitle>
          <Help>Read from the SIM every 2 seconds. Bytes that change are marked for 10 seconds.</Help>
        </CardHeader>
        <CardContent>
          <div className="overflow-x-auto rounded-md border">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>File</TableHead>
                  <TableHead>FID</TableHead>
                  <TableHead>DF</TableHead>
                  <TableHead>Decoded</TableHead>
                  <TableHead>Hex</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {card.files.length === 0 ? (
                  <TableRow>
                    <TableCell colSpan={5} className="text-muted-foreground">
                      No files.
                    </TableCell>
                  </TableRow>
                ) : (
                  card.files.map((f) => {
                    const ch = changes.current.get(f.path)
                    const fresh = !!ch && now - ch.at < HIGHLIGHT_MS
                    return (
                      <TableRow key={f.path} className={cn("align-top transition-colors", fresh && "bg-amber-50")}>
                        <TableCell>
                          <p className="font-medium">{f.name}</p>
                          <p className="text-xs text-muted-foreground">
                            {f.hidden
                              ? `Not shown: ${f.reason ?? "secret"}`
                              : `${(f.structure ?? "").replace("_", " ")}, ${f.size ?? 0} bytes${f.record_len ? `, records of ${f.record_len}` : ""}`}
                          </p>
                          {ch && (
                            <p className={cn("text-xs", fresh ? "font-medium text-amber-800" : "text-muted-foreground")} aria-live="polite">
                              changed at {formatClock(new Date(ch.at))}
                            </p>
                          )}
                        </TableCell>
                        <TableCell className="font-mono text-xs">{f.fid}</TableCell>
                        <TableCell className="text-xs">{f.df}</TableCell>
                        <TableCell className="max-w-[18rem]">
                          <Decoded file={f} />
                        </TableCell>
                        <TableCell className="max-w-[24rem]">
                          {f.hidden ? (
                            <span className="text-muted-foreground">—</span>
                          ) : f.hex == null ? (
                            <span className="text-xs text-muted-foreground">{f.redacted ?? "Not shown"}</span>
                          ) : (
                            <HexDiff hex={f.hex} prev={ch?.prev} fresh={fresh} />
                          )}
                        </TableCell>
                      </TableRow>
                    )
                  })
                )}
              </TableBody>
            </Table>
          </div>
        </CardContent>
      </Card>
    </div>
  )
}

function SimView() {
  const config = useConfig()
  const router = useRouter()
  const params = useSearchParams()
  const chosen = params.get("card") ?? ""

  const list = useQuery({
    queryKey: ["simview", "cards", config.simViewBase],
    queryFn: () => simViewAPI.cards(config.simViewBase),
    enabled: !!config.simViewBase,
    refetchInterval: 15_000,
    retry: false,
  })

  // Pick the first card when none is in the URL.
  useEffect(() => {
    if (!chosen && list.data && list.data.length > 0) {
      router.replace(`/sim/?card=${encodeURIComponent(list.data[0].id)}`)
    }
  }, [chosen, list.data, router])

  if (!config.loaded) return <Loading />
  if (!config.simViewBase) return <Notice>The SIM view is not set up on this installation.</Notice>

  return (
    <div className="space-y-6">
      <PageHeader
        title="SIM view"
        description="The files on a lab SIM, read directly from the card. Run a campaign and watch the files change here."
      />
      <div className="max-w-md space-y-1.5">
        <Label htmlFor="sim-card">Card</Label>
        <NativeSelect
          id="sim-card"
          value={chosen}
          onChange={(e) => router.replace(`/sim/?card=${encodeURIComponent(e.target.value)}`)}
          disabled={!list.data}
        >
          {!chosen && <option value="">Choose a card</option>}
          {(list.data ?? []).map((c) => (
            <option key={c.id} value={c.id}>
              {c.label} · {c.iccid}
            </option>
          ))}
        </NativeSelect>
      </div>
      <ErrorBox error={list.error} />
      {list.data && list.data.length === 0 && <Notice>The SIM view service has no cards.</Notice>}
      {chosen && <SimCardFiles base={config.simViewBase} cardId={chosen} />}
    </div>
  )
}

export default function SimPage() {
  return (
    <Suspense fallback={<Loading />}>
      <SimView />
    </Suspense>
  )
}
