"use client"

import React from "react"
import { useQuery } from "@tanstack/react-query"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { DefinitionList, ErrorBox, Notice } from "@/components/common"
import { ApiError, cardsAPI, scp81API } from "@/lib/api"
import { formatDateTime } from "@/lib/format"

/** The card's keys by key set: check values only, never values. */
export function CardKeys({ id }: { id: string }) {
  const keys = useQuery({ queryKey: ["card", id, "keys"], queryFn: () => cardsAPI.keys(id) })
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">Keys</CardTitle>
        <CardDescription>Stored encrypted. Shown by key check value (KCV); values are never displayed.</CardDescription>
      </CardHeader>
      <CardContent>
        <ErrorBox error={keys.error} />
        {(keys.data?.length ?? 0) === 0 ? (
          <Notice>No keys stored for this card.</Notice>
        ) : (
          <div className="rounded-md border">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Key set</TableHead>
                  <TableHead>Key</TableHead>
                  <TableHead>Type</TableHead>
                  <TableHead>Algorithm</TableHead>
                  <TableHead>KCV</TableHead>
                  <TableHead>Status</TableHead>
                  <TableHead>Source</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {keys.data!.map((k) => (
                  <TableRow key={`${k.kvn}-${k.kid}`}>
                    <TableCell className="tabular-nums">{k.kvn}</TableCell>
                    <TableCell className="tabular-nums">{k.kid}</TableCell>
                    <TableCell>{k.type}</TableCell>
                    <TableCell>
                      {k.algorithm} ({k.length} bytes)
                    </TableCell>
                    <TableCell className="font-mono text-xs">
                      {k.kcv} <span className="text-muted-foreground">{k.kcv_method}, {k.kcv_source}</span>
                    </TableCell>
                    <TableCell>{k.status}</TableCell>
                    <TableCell className="text-xs">
                      {k.source_file ?? "—"}
                      {k.source_line ? `:${k.source_line}` : ""}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
      </CardContent>
    </Card>
  )
}

/** SCP81 settings and recent admin sessions; hidden when SCP81 is off. */
export function CardSCP81({ id }: { id: string }) {
  const status = useQuery({ queryKey: ["scp81"], queryFn: () => scp81API.status() })
  const enabled = status.data?.enabled === true
  const settings = useQuery({
    queryKey: ["card", id, "scp81"],
    queryFn: () => cardsAPI.scp81(id),
    enabled,
    retry: (n, err) => !(err instanceof ApiError && err.status === 404) && n < 2,
  })
  const sessions = useQuery({
    queryKey: ["scp81", "sessions", id],
    queryFn: () => scp81API.sessions({ card_id: id }),
    enabled,
    refetchInterval: 5000,
  })
  if (!enabled) return null
  const missing = settings.error instanceof ApiError && settings.error.status === 404
  const s = settings.data
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">Admin over HTTPS (SCP81)</CardTitle>
        <CardDescription>How the card is told to connect, how it identifies itself, and its admin sessions.</CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        {missing ? (
          <Notice>No SCP81 settings: set them with PUT /api/v1/cards/{id}/scp81 before an SCP81 campaign.</Notice>
        ) : (
          <ErrorBox error={settings.error} />
        )}
        {s && (
          <DefinitionList
            items={[
              ["Security domain", <span className="font-mono text-xs">{s.sd_aid}</span>],
              [
                "PSK identity",
                s.identity_format === "sgp02" ? (
                  `SGP.02, EID ${s.eid}`
                ) : (
                  <span className="font-mono text-xs break-all">{s.opaque_identity}</span>
                ),
              ],
              ["Key set", `KVN ${s.kvn}, PSK key ${s.psk_kid}`],
              ["PSK", s.psk_source === "derived" ? `derived (${s.psk_deriver}, ${s.psk_master_key_ref})` : "stored"],
              [
                "Connects to",
                s.connect_ip ? `${s.connect_ip}:${s.connect_port}${s.http_host ? ` (Host ${s.http_host})` : ""} — from ${s.endpoint_source}` : "not set",
              ],
            ]}
          />
        )}
        <ErrorBox error={sessions.error} />
        {(sessions.data?.length ?? 0) > 0 && (
          <div className="rounded-md border">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Started</TableHead>
                  <TableHead>Status</TableHead>
                  <TableHead>TLS</TableHead>
                  <TableHead>Scripts</TableHead>
                  <TableHead>Error</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {sessions.data!.map((x) => (
                  <TableRow key={x.id}>
                    <TableCell className="text-xs">{formatDateTime(x.created_at)}</TableCell>
                    <TableCell>
                      {x.status}
                      {x.resumes > 0 ? `, resumed ${x.resumes}×` : ""}
                    </TableCell>
                    <TableCell className="text-xs">
                      {x.cipher ?? "—"} {x.max_fragment_length ? `MFL ${x.max_fragment_length}` : ""}
                    </TableCell>
                    <TableCell className="tabular-nums">{Array.isArray(x.steps) ? x.steps.length : 0}</TableCell>
                    <TableCell className="text-xs">{x.error ?? ""}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
      </CardContent>
    </Card>
  )
}
