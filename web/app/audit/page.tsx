"use client"

import React, { useState } from "react"
import { keepPreviousData, useMutation, useQuery } from "@tanstack/react-query"
import { Download } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { ErrorBox, NativeSelect, PageHeader, Pager, StatusPill } from "@/components/common"
import { RequirePermission } from "@/components/require-permission"
import { auditAPI } from "@/lib/api"
import { formatDateTime } from "@/lib/format"
import type { AuditEvent } from "@/lib/types"

const AREAS: [string, string][] = [
  ["", "Everything"],
  ["campaign.", "Campaigns"],
  ["key.", "Key imports"],
  ["card.", "Cards"],
  ["card_group.", "Card groups"],
  ["profile.", "Profiles"],
  ["application.", "Applications"],
  ["script.", "Scripts"],
  ["cap_file.", "CAP files"],
  ["user.", "Users"],
  ["api_key.", "API keys"],
  ["auth.", "Sign-ins"],
  ["smsc_link.", "SMSC link"],
  ["simulation.", "Simulations"],
  ["locations.", "Location tables"],
]

const OUTCOME_TONE = { ok: "success", denied: "warning", failed: "danger" } as const
const OUTCOME_LABEL = { ok: "Done", denied: "Refused", failed: "Failed" } as const

function actor(e: AuditEvent): string {
  switch (e.actor_kind) {
    case "key":
      return `API key ${e.actor_name}`
    case "console":
      return `${e.actor_name} (IDNTEQ console)`
    case "engine":
      return "The engine"
    case "anonymous":
      return e.actor_name ? `${e.actor_name} (not signed in)` : "Not signed in"
  }
  return e.actor_name
}

function AuditList() {
  const [page, setPage] = useState(1)
  const [action, setAction] = useState("")
  const [actorName, setActorName] = useState("")
  const [outcome, setOutcome] = useState("")
  const [objectId, setObjectId] = useState("")
  const params = { page, page_size: 50, action, actor: actorName.trim(), outcome, object_id: objectId.trim() }
  const list = useQuery({ queryKey: ["audit", params], queryFn: () => auditAPI.list(params), placeholderData: keepPreviousData })
  const exp = useMutation({ mutationFn: () => auditAPI.export({ action, actor: actorName.trim(), outcome, object_id: objectId.trim() }) })
  const reset = (fn: (v: string) => void) => (v: string) => {
    fn(v)
    setPage(1)
  }

  return (
    <div className="space-y-6">
      <PageHeader
        title="Audit trail"
        description="Who started, paused or aborted what, who loaded keys and who changed users and settings. Entries cannot be changed or removed. Key values are never recorded."
        actions={
          <Button variant="outline" onClick={() => exp.mutate()} disabled={exp.isPending}>
            <Download className="mr-2 h-4 w-4" /> Export CSV
          </Button>
        }
      />
      <div className="grid gap-4 md:grid-cols-4">
        <div className="space-y-1.5">
          <Label htmlFor="audit-area">Area</Label>
          <NativeSelect id="audit-area" value={action} onChange={(e) => reset(setAction)(e.target.value)}>
            {AREAS.map(([v, l]) => (
              <option key={v} value={v}>
                {l}
              </option>
            ))}
          </NativeSelect>
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="audit-actor">Who</Label>
          <Input id="audit-actor" value={actorName} onChange={(e) => reset(setActorName)(e.target.value)} placeholder="user or key name" />
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="audit-outcome">Result</Label>
          <NativeSelect id="audit-outcome" value={outcome} onChange={(e) => reset(setOutcome)(e.target.value)}>
            <option value="">Any</option>
            <option value="ok">Done</option>
            <option value="denied">Refused</option>
            <option value="failed">Failed</option>
          </NativeSelect>
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="audit-object">Object ID</Label>
          <Input id="audit-object" className="font-mono" value={objectId} onChange={(e) => reset(setObjectId)(e.target.value)} placeholder="campaign or card ID" />
        </div>
      </div>
      <ErrorBox error={list.error ?? exp.error} />
      <div className="rounded-md border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>When</TableHead>
              <TableHead>Who</TableHead>
              <TableHead>What</TableHead>
              <TableHead>Details</TableHead>
              <TableHead>Result</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {(list.data?.data ?? []).map((e) => (
              <TableRow key={e.id}>
                <TableCell className="whitespace-nowrap text-sm">{formatDateTime(e.at)}</TableCell>
                <TableCell className="text-sm">
                  {actor(e)}
                  {e.actor_role && <div className="text-xs text-muted-foreground">{e.actor_role.replace("_", " ")}</div>}
                </TableCell>
                <TableCell className="font-mono text-xs">{e.action}</TableCell>
                <TableCell className="text-sm">
                  {e.summary}
                  {e.object_id && <div className="font-mono text-xs text-muted-foreground">{e.object_id}</div>}
                </TableCell>
                <TableCell>
                  <StatusPill tone={OUTCOME_TONE[e.outcome]}>{OUTCOME_LABEL[e.outcome]}</StatusPill>
                </TableCell>
              </TableRow>
            ))}
            {list.data && list.data.data.length === 0 && (
              <TableRow>
                <TableCell colSpan={5} className="text-muted-foreground">
                  Nothing recorded for this filter.
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      </div>
      {list.data && <Pager page={page} totalPages={list.data.total_pages} total={list.data.total} onChange={setPage} />}
    </div>
  )
}

export default function AuditPage() {
  return (
    <RequirePermission need="admin">
      <AuditList />
    </RequirePermission>
  )
}
