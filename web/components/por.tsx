"use client"

import React from "react"
import { useQuery } from "@tanstack/react-query"
import { DefinitionList, ErrorBox, Hex, Loading, Notice, StatusPill } from "@/components/common"
import { messagesAPI } from "@/lib/api"
import { formatDateTime, swText, TRANSPORT_LABEL } from "@/lib/format"
import type { Message, PoR } from "@/lib/types"

export function PorStatus({ por }: { por: PoR | null | undefined }) {
  if (!por) return <span className="text-muted-foreground">—</span>
  return <StatusPill tone={por.ok ? "success" : "danger"}>{por.status_text || (por.ok ? "OK" : `Error ${por.status_code}`)}</StatusPill>
}

/** The decoded Proof of Receipt as a list of facts. */
export function PorDetails({ por }: { por: PoR }) {
  return (
    <DefinitionList
      items={[
        ["Result", <PorStatus key="s" por={por} />],
        ["Status code", `${por.status_code}`],
        ["Commands executed", `${por.commands_executed}`],
        ["Last status word", swText(por.last_sw)],
        ["Counter", <code key="c" className="font-mono text-xs">{String(por.counter ?? "—")}</code>],
        ["TAR", <code key="t" className="font-mono text-xs">{por.tar || "—"}</code>],
        ["Checksum verified", por.authenticated ? "Yes" : "No"],
        ["Came back in", TRANSPORT_LABEL[por.transport] ?? por.transport ?? "—"],
        ["Response data", <Hex key="r" value={por.response_data_hex} empty="None" />],
      ]}
    />
  )
}

function MessageBlock({ title, help, m, hidePor }: { title: string; help: string; m: Message; hidePor?: boolean }) {
  const isMT = m.direction.toUpperCase() === "MT"
  return (
    <section className="space-y-3 rounded-md border p-4">
      <div>
        <h3 className="font-medium">{title}</h3>
        <p className="text-xs text-muted-foreground">{help}</p>
      </div>
      <DefinitionList
        items={[
          ["Status", m.status || "—"],
          ["Created", formatDateTime(m.created_at)],
          ["Updated", formatDateTime(m.updated_at)],
          ...(isMT
            ? ([
                ["Counter", <code key="c" className="font-mono text-xs">{m.counter == null ? "—" : String(m.counter)}</code>],
                ["SMSC message id", m.smpp_message_id || "—"],
                ["Delivery report", m.dlr_status || "—"],
                ["Commands (script)", <Hex key="s" value={m.script_hex} />],
                ["Secured packet sent", <Hex key="p" value={m.secured_hex} />],
                ["SMS-DELIVER-REPORT", <Hex key="d" value={m.deliver_report_hex} empty="None (PoR came as a separate SMS or not yet)" />],
              ] as [React.ReactNode, React.ReactNode][])
            : ([["Packet received", <Hex key="p" value={m.secured_hex} />]] as [React.ReactNode, React.ReactNode][])),
          ...(m.error ? ([["Error", <span key="e" className="text-destructive">{m.error}</span>]] as [React.ReactNode, React.ReactNode][]) : []),
        ]}
      />
      {m.por && !hidePor && (
        <div className="space-y-2 border-t pt-3">
          <h4 className="text-sm font-medium">Decoded PoR</h4>
          <PorDetails por={m.por} />
        </div>
      )}
    </section>
  )
}

/** MT messages sent to a card in a campaign, each with the MO that answered it. */
export function MessagePairs({ campaignId, cardId }: { campaignId?: string; cardId: string }) {
  const q = useQuery({
    queryKey: ["messages", { campaignId, cardId }],
    queryFn: () => messagesAPI.list({ campaign_id: campaignId, card_id: cardId, page_size: 50 }),
    refetchInterval: 3000,
  })
  if (q.isLoading) return <Loading />
  if (q.error) return <ErrorBox error={q.error} />
  const msgs = q.data?.data ?? []
  if (msgs.length === 0) return <Notice>No messages for this card yet.</Notice>

  const byId = new Map(msgs.map((m) => [m.id, m]))
  const mts = msgs.filter((m) => m.direction.toUpperCase() === "MT")
  const orphanMOs = msgs.filter((m) => m.direction.toUpperCase() !== "MT" && !(m.mt_id && byId.has(m.mt_id)))

  return (
    <div className="space-y-6">
      {mts.map((mt, i) => {
        const mo = mt.mo_id ? byId.get(mt.mo_id) : undefined
        return (
          <div key={mt.id} className="space-y-3">
            <h3 className="text-sm font-semibold">
              Exchange {mts.length - i} <span className="font-normal text-muted-foreground">· {formatDateTime(mt.created_at)}</span>
            </h3>
            <MessageBlock title="Sent to the card (MT)" help="The SMS carrying the commands." m={mt} hidePor={!!mo?.por} />
            {mo ? (
              <MessageBlock title="Answer from the card (MO)" help="The SMS the card sent back with the PoR." m={mo} />
            ) : mt.mo_id ? (
              <Notice>The answer {mt.mo_id} is outside this list.</Notice>
            ) : (
              <Notice>
                {mt.por ? "The PoR came back in the delivery report; there is no separate answer SMS." : "No answer from the card yet."}
              </Notice>
            )}
          </div>
        )
      })}
      {orphanMOs.map((mo) => (
        <MessageBlock key={mo.id} title="Message from the card (MO)" help="Not linked to a message sent by this campaign." m={mo} />
      ))}
    </div>
  )
}

function LinkedMessage({ id, title, help }: { id: string; title: string; help: string }) {
  const q = useQuery({ queryKey: ["message", id], queryFn: () => messagesAPI.get(id) })
  if (q.isLoading) return <Loading />
  if (q.error) return <ErrorBox error={q.error} />
  return <MessageBlock title={title} help={help} m={q.data!} />
}

/** One message, with the message it answers or that answered it. */
export function MessageDetail({ message }: { message: Message }) {
  const isMT = message.direction.toUpperCase() === "MT"
  return (
    <div className="space-y-4">
      <MessageBlock
        title={isMT ? "Sent to the card (MT)" : "From the card (MO)"}
        help={isMT ? "The SMS carrying the commands." : "The SMS the card sent back."}
        m={message}
      />
      {isMT && message.mo_id && (
        <LinkedMessage id={message.mo_id} title="Answer from the card (MO)" help="The SMS the card sent back with the PoR." />
      )}
      {!isMT && message.mt_id && <LinkedMessage id={message.mt_id} title="Answers this message (MT)" help="The SMS that carried the commands." />}
    </div>
  )
}
