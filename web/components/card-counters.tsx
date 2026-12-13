"use client"

import React, { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import Link from "next/link"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { ErrorBox, FieldError, Help, Notice, StatusPill } from "@/components/common"
import { cardsAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { formatDateTime } from "@/lib/format"
import type { CardCounter } from "@/lib/types"

const MAX_COUNTER = 2 ** 40 - 1

/** 10 hex digits from a decimal or hex entry; null when it is not a counter. */
function counterHex(v: string): string | null {
  const t = v.trim().toLowerCase().replace(/\s+/g, "")
  if (/^[0-9a-f]{10}$/.test(t)) return t
  if (/^\d+$/.test(t) && +t <= MAX_COUNTER) return (+t).toString(16).padStart(10, "0")
  return null
}

function Resync({ cardId, app, onDone }: { cardId: string; app: CardCounter; onDone: () => void }) {
  // The card's own counter, when its last answer refused ours, is the usual value to resync to.
  const [value, setValue] = useState(app.out_of_step && app.last_por ? app.last_por.counter : app.counter_hex)
  const save = useMutation({
    mutationFn: (hex: string) => cardsAPI.resyncCounter(cardId, app.application_id, hex),
    onSuccess: onDone,
  })
  const hex = counterHex(value)
  return (
    <form
      className="space-y-2 rounded-md border p-3"
      onSubmit={(e) => {
        e.preventDefault()
        if (hex && window.confirm(`Set the counter of ${app.application_name} to ${hex}? The next command uses ${hex} + 1.`)) save.mutate(hex)
      }}
    >
      <Label htmlFor={`resync-${app.application_id}`}>New counter for {app.application_name}</Label>
      <div className="flex flex-wrap items-center gap-2">
        <Input
          id={`resync-${app.application_id}`}
          className="w-44 font-mono"
          value={value}
          onChange={(e) => setValue(e.target.value)}
          aria-describedby={`resync-${app.application_id}-help`}
        />
        <Button type="submit" size="sm" disabled={!hex || save.isPending}>
          Save
        </Button>
        <Button type="button" variant="ghost" size="sm" onClick={onDone}>
          Cancel
        </Button>
      </div>
      <Help id={`resync-${app.application_id}-help`}>
        The last counter the card has seen, as 10 hex digits or a decimal number. The next command uses one more. Take it from the card&apos;s
        last answer when the card says the counter is too low.
      </Help>
      <FieldError message={value && !hex ? "Enter 10 hex digits or a decimal number up to 1099511627775." : null} />
      <ErrorBox error={save.error} />
    </form>
  )
}

/** Replay counters per application: the engine's value, the card's last answer, and a resync. */
export function CardCounters({ id }: { id: string }) {
  const { can } = useAuth()
  const qc = useQueryClient()
  const [editing, setEditing] = useState<string | null>(null)
  const counters = useQuery({ queryKey: ["card", id, "counters"], queryFn: () => cardsAPI.counters(id), refetchInterval: 5000 })
  const apps = counters.data?.data ?? []
  const busy = counters.data?.busy ?? ""
  const done = () => {
    setEditing(null)
    qc.invalidateQueries({ queryKey: ["card", id, "counters"] })
  }
  return (
    <Card>
      <CardHeader>
        <CardTitle>Counters</CardTitle>
        <CardDescription>
          Each application keeps a counter the card checks so old commands cannot be replayed. The engine sends a higher value each time.
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-3">
        <ErrorBox error={counters.error} />
        {apps.length === 0 ? (
          <Notice>The card&apos;s profile has no applications.</Notice>
        ) : (
          <div className="rounded-md border">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Application</TableHead>
                  <TableHead>TAR</TableHead>
                  <TableHead>Engine</TableHead>
                  <TableHead>Card&apos;s last answer</TableHead>
                  <TableHead />
                </TableRow>
              </TableHeader>
              <TableBody>
                {apps.map((k) => (
                  <TableRow key={k.application_id}>
                    <TableCell>
                      {k.application_name}
                      <div className="text-xs text-muted-foreground">{k.counter_mode}</div>
                    </TableCell>
                    <TableCell className="font-mono text-xs">{k.tar}</TableCell>
                    <TableCell className="font-mono text-xs">{k.counter_hex}</TableCell>
                    <TableCell className="text-xs">
                      {k.last_por ? (
                        <>
                          <span className="font-mono">{k.last_por.counter}</span>{" "}
                          <StatusPill tone={k.out_of_step ? "danger" : k.last_por.status_code === 0 ? "success" : "warning"}>
                            {k.last_por.status_text}
                          </StatusPill>
                          <div className="text-muted-foreground">{formatDateTime(k.last_por.at)}</div>
                        </>
                      ) : (
                        "—"
                      )}
                    </TableCell>
                    <TableCell className="text-right">
                      {can("operate") && !busy && editing !== k.application_id && (
                        <Button variant={k.out_of_step ? "default" : "outline"} size="sm" onClick={() => setEditing(k.application_id)}>
                          Resync
                        </Button>
                      )}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
        {editing && apps.find((a) => a.application_id === editing) && (
          <Resync key={editing} cardId={id} app={apps.find((a) => a.application_id === editing)!} onDone={done} />
        )}
        {busy && can("operate") && (
          <Help>
            The card is in the campaign {busy}, which is running or paused. Its counters can be resynced once that campaign has ended.{" "}
            <Link href="/campaigns/" className="text-primary hover:underline">
              Campaigns
            </Link>
          </Help>
        )}
        {counters.data?.time_floor && (
          <Help>This engine starts every new counter at the current unix time at least, so a resync to a lower value has no effect.</Help>
        )}
      </CardContent>
    </Card>
  )
}
