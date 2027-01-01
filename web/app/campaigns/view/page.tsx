"use client"

import React, { Suspense, useMemo, useState } from "react"
import Link from "next/link"
import { useSearchParams } from "next/navigation"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Cpu, Globe2, Pause, Play, RotateCcw, Square } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Progress } from "@/components/ui/progress"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import {
  BackLink,
  DefinitionList,
  ErrorBox,
  Hex,
  Loading,
  NativeSelect,
  Notice,
  PageHeader,
  Pager,
  StatusPill,
} from "@/components/common"
import { MessagePairs, PorDetails, PorStatus } from "@/components/por"
import { CampaignSettings, ExportResults } from "@/components/campaign-settings"
import { campaignsAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { useConfig } from "@/lib/config"
import {
  CAMPAIGN_STATUS_LABEL,
  CARD_STATUS_LABEL,
  campaignTone,
  cardTone,
  formatDateTime,
  spacedHex,
  swText,
  TRANSPORT_LABEL,
} from "@/lib/format"
import { simViewAPI } from "@/lib/simview"
import type { Campaign, CampaignCard, CampaignCardStatus } from "@/lib/types"

function Stat({ label, value, tone }: { label: string; value: number; tone?: string }) {
  return (
    <div className="rounded-md border p-3">
      <p className="text-xs text-muted-foreground">{label}</p>
      <p className={`text-xl font-semibold tabular-nums ${tone ?? ""}`}>{value}</p>
    </div>
  )
}

function Actions({ campaign }: { campaign: Campaign }) {
  const { can } = useAuth()
  const qc = useQueryClient()
  const act = useMutation({
    mutationFn: (fn: () => Promise<unknown>) => fn(),
    onSettled: () => qc.invalidateQueries({ queryKey: ["campaign", campaign.id] }),
  })
  if (!can("operate")) return null
  const s = campaign.status
  const id = campaign.id
  const failed = campaign.stats?.failed ?? 0
  return (
    <div className="flex flex-col items-end gap-2">
      <div className="flex flex-wrap gap-2">
        {(s === "draft" || s === "scheduled") && (
          <Button
            onClick={() => act.mutate(() => campaignsAPI.start(id))}
            disabled={act.isPending || (campaign.approval_required && !campaign.approved_by)}
            title={campaign.approval_required && !campaign.approved_by ? "Needs a second person's approval first" : undefined}
          >
            <Play className="mr-2 h-4 w-4" /> Start
          </Button>
        )}
        {s === "running" && (
          <Button variant="outline" onClick={() => act.mutate(() => campaignsAPI.pause(id))} disabled={act.isPending}>
            <Pause className="mr-2 h-4 w-4" /> Pause
          </Button>
        )}
        {s === "paused" && (
          <Button onClick={() => act.mutate(() => campaignsAPI.resume(id))} disabled={act.isPending}>
            <Play className="mr-2 h-4 w-4" /> Resume
          </Button>
        )}
        {failed > 0 && !campaign.card_results_deleted && s !== "running" && s !== "draft" && s !== "aborted" && (
          <Button variant="outline" onClick={() => act.mutate(() => campaignsAPI.retryFailed(id))} disabled={act.isPending}>
            <RotateCcw className="mr-2 h-4 w-4" /> Retry failed cards
          </Button>
        )}
        {(s === "running" || s === "paused" || s === "scheduled") && (
          <Button
            variant="destructive"
            disabled={act.isPending}
            onClick={() => {
              if (window.confirm("Abort this campaign? Cards that have not finished will not be sent anything more.")) {
                act.mutate(() => campaignsAPI.abort(id))
              }
            }}
          >
            <Square className="mr-2 h-4 w-4" /> Abort
          </Button>
        )}
      </div>
      {act.error && <ErrorBox error={act.error} />}
    </div>
  )
}

function PorCell({ row }: { row: CampaignCard }) {
  const por = row.por
  if (!por) return <span className="text-muted-foreground">—</span>
  return (
    <div className="space-y-1">
      <PorStatus por={por} />
      <p className="text-xs text-muted-foreground">
        SW {swText(por.last_sw)} · {por.commands_executed} command{por.commands_executed === 1 ? "" : "s"} run
      </p>
      <p className="text-xs text-muted-foreground">
        Counter <span className="font-mono">{String(por.counter)}</span> · CC verified {por.authenticated ? "yes" : "no"} ·{" "}
        {TRANSPORT_LABEL[por.transport] ?? por.transport}
      </p>
    </div>
  )
}

function CardDetail({
  campaignId,
  messagesDeletedBefore,
  row,
  simLink,
  onClose,
}: {
  campaignId: string
  messagesDeletedBefore: string | null
  row: CampaignCard | null
  simLink?: string
  onClose: () => void
}) {
  return (
    <Dialog open={!!row} onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-h-[90vh] max-w-3xl overflow-y-auto">
        {row && (
          <>
            <DialogHeader>
              <DialogTitle>Card {row.iccid}</DialogTitle>
              <DialogDescription>
                MSISDN {row.msisdn} · {CARD_STATUS_LABEL[row.status] ?? row.status} · attempt {row.attempts}
              </DialogDescription>
            </DialogHeader>
            <div className="flex gap-3 text-sm">
              <Link href={`/cards/view/?id=${row.card_id}`} className="text-primary hover:underline">
                Open the card
              </Link>
              {simLink && (
                <Link href={simLink} className="text-primary hover:underline">
                  Watch the SIM
                </Link>
              )}
            </div>
            {row.last_error && <ErrorBox error={row.last_error} />}
            {row.por && (
              <section className="space-y-2 rounded-md border p-4">
                <h3 className="font-medium">Last PoR</h3>
                <p className="text-xs text-muted-foreground">
                  PoR (Proof of Receipt): the card&apos;s answer saying whether it ran the commands.
                </p>
                <PorDetails por={row.por} />
              </section>
            )}
            {messagesDeletedBefore && (
              <Notice>
                SMS from before {formatDateTime(messagesDeletedBefore)} have been deleted from the message log. A missing SMS below does not
                mean that none was sent. The status above is the card&apos;s last one.
              </Notice>
            )}
            <MessagePairs campaignId={campaignId} cardId={row.card_id} />
          </>
        )}
      </DialogContent>
    </Dialog>
  )
}

function CampaignView({ id }: { id: string }) {
  const config = useConfig()
  const [statusFilter, setStatusFilter] = useState("")
  const [page, setPage] = useState(1)
  const [openRow, setOpenRow] = useState<CampaignCard | null>(null)

  const campaign = useQuery({
    queryKey: ["campaign", id],
    queryFn: () => campaignsAPI.get(id),
    refetchInterval: (q) => {
      const s = q.state.data?.status
      return s === "running" || s === "scheduled" ? 2000 : 10000
    },
  })
  const running = campaign.data?.status === "running" || campaign.data?.status === "scheduled"
  const cards = useQuery({
    queryKey: ["campaign", id, "cards", { statusFilter, page }],
    queryFn: () => campaignsAPI.cards(id, { status: statusFilter, page, page_size: 100 }),
    enabled: campaign.data?.card_results_deleted === false,
    // The list by status reads the states of all cards.
    refetchInterval: running && !statusFilter ? 2000 : 10000,
  })

  const simCards = useQuery({
    queryKey: ["simview", "cards", config.simViewBase],
    queryFn: () => simViewAPI.cards(config.simViewBase),
    enabled: !!config.simViewBase,
    staleTime: 60_000,
    retry: false,
  })
  const simByIccid = useMemo(() => new Map((simCards.data ?? []).map((s) => [s.iccid, s.id])), [simCards.data])
  const simLinkFor = (iccid: string) => {
    const sid = simByIccid.get(iccid)
    return sid ? `/sim/?card=${encodeURIComponent(sid)}` : undefined
  }
  const firstSimLink = (cards.data?.data ?? []).map((r) => simLinkFor(r.iccid)).find(Boolean)

  if (campaign.isLoading) return <Loading />
  if (campaign.error) return <ErrorBox error={campaign.error} />
  const c = campaign.data!
  const st = c.stats ?? { total: 0, pending: 0, queued: 0, in_progress: 0, completed: 0, failed: 0, unknown: 0, skipped: 0, progress_percent: 0 }
  const liveRow = openRow ? cards.data?.data.find((r) => r.card_id === openRow.card_id) ?? openRow : null

  return (
    <div className="space-y-6">
      <PageHeader
        kicker="Campaign"
        back={<BackLink href="/campaigns/">Campaigns</BackLink>}
        title={
          <span className="flex flex-wrap items-center gap-3">
            {c.name}
            <StatusPill tone={campaignTone(c.status)}>{CAMPAIGN_STATUS_LABEL[c.status] ?? c.status}</StatusPill>
          </span>
        }
        description={c.summary || undefined}
        actions={
          <>
            <Button variant="outline" asChild>
              <Link href={`/globe/?campaign=${c.id}`}>
                <Globe2 className="mr-2 h-4 w-4" /> Show on the globe
              </Link>
            </Button>
            {firstSimLink && (
              <Button variant="outline" asChild>
                <Link href={firstSimLink}>
                  <Cpu className="mr-2 h-4 w-4" /> Watch the SIM
                </Link>
              </Button>
            )}
            <Actions campaign={c} />
          </>
        }
      />

      <Card>
        <CardContent className="space-y-4 pt-6">
          <div className="flex items-center gap-3">
            <Progress value={st.progress_percent} className="h-3" aria-label="Campaign progress" />
            <span className="w-12 text-right text-sm font-medium tabular-nums">{Math.round(st.progress_percent)}%</span>
          </div>
          <div className="grid grid-cols-3 gap-3 md:grid-cols-7">
            <Stat label="Total" value={st.total} />
            <Stat label="Pending" value={st.pending} />
            <Stat label="Queued" value={st.queued} tone={st.queued ? "text-warn" : ""} />
            <Stat label="In progress" value={st.in_progress} tone={st.in_progress ? "text-info" : ""} />
            <Stat label="Completed" value={st.completed} tone={st.completed ? "text-ok" : ""} />
            <Stat label="Failed" value={st.failed} tone={st.failed ? "text-crit-text" : ""} />
            <Stat label="Unknown" value={st.unknown} tone={st.unknown ? "text-warn" : ""} />
          </div>
          {st.queued > 0 && (
            <p className="text-xs text-muted-foreground">
              Queued cards are busy with another campaign. A card runs one campaign at a time, in start order.
            </p>
          )}
          {st.unknown > 0 && (
            <p className="text-xs text-muted-foreground">
              Unknown cards got the command, or may have, but did not confirm it. &quot;Retry failed cards&quot; leaves them out,
              because a new send could run the command twice. Read the changed file with a new campaign before you send again.
            </p>
          )}
          {c.held_by === "no_load_signal" && (
            <Notice>
              No SMS are sent: the SMSC does not report its load. An admin can set a rate cap on the page{" "}
              <Link href="/smsc/" className="text-primary hover:underline">
                SMSC link
              </Link>
              .
            </Notice>
          )}
          {c.held_by === "smsc_load" && <p className="text-xs text-muted-foreground">The SMSC is full. The next SMS go out as it delivers.</p>}
          {!!c.waiting_for_phone && (
            <p className="text-xs text-muted-foreground">
              {c.waiting_for_phone.toLocaleString()} cards wait until their phone is switched on. The SMSC keeps their SMS for a while, usually a day.
              The campaign runs until then.
            </p>
          )}
          <CampaignSettings campaign={c} />
          <DefinitionList
            items={[
              [
                "Type",
                c.campaign_type === "rfm"
                  ? `Template ${c.template_id ?? ""}`
                  : c.campaign_type === "key_rotation"
                    ? "Key rotation"
                    : c.campaign_type === "scp81"
                      ? `SCP81 ${c.template_id ?? ""}`
                      : "Raw commands",
              ],
              ["Attempts per card", `${c.max_attempts}`],
              ["Created", `${formatDateTime(c.created_at)}${c.created_by ? ` by ${c.created_by}` : ""}`],
              ["Started", formatDateTime(c.started_at)],
              ["Finished", formatDateTime(c.completed_at)],
              ...(c.card_results_until ? [["Card results kept until", formatDateTime(c.card_results_until)] as [string, string]] : []),
            ]}
          />
        </CardContent>
      </Card>

      {c.card_results_deleted ? (
        <Card>
          <CardHeader>
            <CardTitle>Cards</CardTitle>
          </CardHeader>
          <CardContent>
            <Notice>
              The result of each card was deleted after the retention period, so failed cards cannot be retried. The totals above are kept. An
              admin sets the period on the settings page.
            </Notice>
          </CardContent>
        </Card>
      ) : (
        <Card>
          <CardHeader className="flex flex-row items-center justify-between space-y-0">
            <CardTitle>Cards</CardTitle>
            <div className="flex items-center gap-2">
            <ExportResults campaign={c} />
            <NativeSelect
              aria-label="Filter cards by status"
              className="h-9 w-64"
              value={statusFilter}
              onChange={(e) => {
                setStatusFilter(e.target.value)
                setPage(1)
              }}
            >
              <option value="">All cards</option>
              {Object.entries(CARD_STATUS_LABEL).map(([k, v]) => (
                <option key={k} value={k}>
                  {v}
                </option>
              ))}
            </NativeSelect>
            </div>
          </CardHeader>
          <CardContent className="space-y-3">
            <p className="text-xs text-muted-foreground">Select a card to see the messages sent and received.</p>
            <ErrorBox error={cards.error} />
            <div className="overflow-x-auto rounded-md border">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Card</TableHead>
                    <TableHead>Status</TableHead>
                    <TableHead>Attempts</TableHead>
                    <TableHead>PoR</TableHead>
                    <TableHead>Response data</TableHead>
                    <TableHead>Last error</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {cards.isLoading ? (
                    <TableRow>
                      <TableCell colSpan={6} className="text-muted-foreground">
                        Loading
                      </TableCell>
                    </TableRow>
                  ) : (cards.data?.data.length ?? 0) === 0 ? (
                    <TableRow>
                      <TableCell colSpan={6} className="text-muted-foreground">
                        No cards{statusFilter ? " with this status" : ""}.
                      </TableCell>
                    </TableRow>
                  ) : (
                    cards.data!.data.map((r) => {
                      const sim = simLinkFor(r.iccid)
                      return (
                        <TableRow
                          key={r.card_id}
                          tabIndex={0}
                          className="cursor-pointer align-top"
                          onClick={() => setOpenRow(r)}
                          onKeyDown={(e) => {
                            if (e.key === "Enter" || e.key === " ") {
                              e.preventDefault()
                              setOpenRow(r)
                            }
                          }}
                          aria-label={`Card ${r.iccid}, ${CARD_STATUS_LABEL[r.status] ?? r.status}`}
                        >
                          <TableCell>
                            <p className="font-mono text-xs">{r.iccid}</p>
                            <p className="font-mono text-xs text-muted-foreground">{r.msisdn}</p>
                            {sim && (
                              <Link
                                href={sim}
                                onClick={(e) => e.stopPropagation()}
                                className="text-xs text-primary hover:underline"
                              >
                                Watch the SIM
                              </Link>
                            )}
                          </TableCell>
                          <TableCell>
                            <StatusPill tone={cardTone(r.status)}>{CARD_STATUS_LABEL[r.status as CampaignCardStatus] ?? r.status}</StatusPill>
                            {r.total_steps > 1 && (
                              <p className="mt-1 text-xs text-muted-foreground">
                                Step {r.step} of {r.total_steps}
                              </p>
                            )}
                          </TableCell>
                          <TableCell className="tabular-nums">{r.attempts}</TableCell>
                          <TableCell>
                            <PorCell row={r} />
                          </TableCell>
                          <TableCell className="max-w-[16rem]">
                            {r.response_data_hex ? (
                              <code className="break-all font-mono text-xs">{spacedHex(r.response_data_hex)}</code>
                            ) : (
                              <span className="text-muted-foreground">—</span>
                            )}
                          </TableCell>
                          <TableCell className="max-w-[16rem] text-xs text-destructive">{r.last_error || ""}</TableCell>
                        </TableRow>
                      )
                    })
                  )}
                </TableBody>
              </Table>
            </div>
            {cards.data && <Pager page={cards.data.page} totalPages={cards.data.total_pages} total={cards.data.total} onChange={setPage} />}
          </CardContent>
        </Card>
      )}

      {c.commands && c.commands.length > 0 && (
        <Card>
          <CardHeader>
            <CardTitle>Commands</CardTitle>
          </CardHeader>
          <CardContent className="space-y-4">
            {c.commands.map((cmd) => (
              <div key={cmd.sequence} className="space-y-1">
                <p className="text-sm">
                  {cmd.sequence}. {cmd.application_name} <span className="text-muted-foreground">(TAR {cmd.tar})</span>
                  {!cmd.expect_response && <span className="text-muted-foreground"> · does not wait for PoR</span>}
                </p>
                <Hex value={cmd.script_hex} />
              </div>
            ))}
            {c.template_params && Object.keys(c.template_params).length > 0 && (
              <div className="space-y-1 border-t pt-3">
                <p className="text-xs text-muted-foreground">Template values</p>
                <pre className="overflow-x-auto rounded bg-muted p-2 text-xs">{JSON.stringify(c.template_params, null, 2)}</pre>
              </div>
            )}
          </CardContent>
        </Card>
      )}

      <CardDetail
        campaignId={id}
        messagesDeletedBefore={c.messages_deleted_before}
        row={liveRow}
        simLink={liveRow ? simLinkFor(liveRow.iccid) : undefined}
        onClose={() => setOpenRow(null)}
      />
    </div>
  )
}

function Inner() {
  const id = useSearchParams().get("id")
  if (!id) return <Notice>No campaign chosen. Open one from the campaign list.</Notice>
  return <CampaignView id={id} />
}

export default function CampaignViewPage() {
  return (
    <Suspense fallback={<Loading />}>
      <Inner />
    </Suspense>
  )
}
