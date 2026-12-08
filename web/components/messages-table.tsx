"use client"

import React, { useState } from "react"
import Link from "next/link"
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { MessageDetail, PorStatus } from "@/components/por"
import { formatDateTime } from "@/lib/format"
import type { Message } from "@/lib/types"

export function MessagesTable({
  messages,
  loading,
  showCard = true,
}: {
  messages: Message[]
  loading?: boolean
  showCard?: boolean
}) {
  const [open, setOpen] = useState<Message | null>(null)
  const cols = showCard ? 7 : 6
  return (
    <>
      <div className="overflow-x-auto rounded-md border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Time</TableHead>
              <TableHead>Direction</TableHead>
              {showCard && <TableHead>MSISDN</TableHead>}
              <TableHead>Status</TableHead>
              <TableHead>Delivery report</TableHead>
              <TableHead>PoR</TableHead>
              <TableHead>Campaign</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {loading ? (
              <TableRow>
                <TableCell colSpan={cols} className="text-muted-foreground">
                  Loading
                </TableCell>
              </TableRow>
            ) : messages.length === 0 ? (
              <TableRow>
                <TableCell colSpan={cols} className="text-muted-foreground">
                  No messages.
                </TableCell>
              </TableRow>
            ) : (
              messages.map((m) => (
                <TableRow
                  key={m.id}
                  tabIndex={0}
                  className="cursor-pointer"
                  onClick={() => setOpen(m)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter" || e.key === " ") {
                      e.preventDefault()
                      setOpen(m)
                    }
                  }}
                >
                  <TableCell className="whitespace-nowrap text-sm">{formatDateTime(m.created_at)}</TableCell>
                  <TableCell className="text-sm">{m.direction.toUpperCase() === "MT" ? "To card (MT)" : "From card (MO)"}</TableCell>
                  {showCard && <TableCell className="font-mono text-xs">{m.msisdn}</TableCell>}
                  <TableCell className="text-sm">
                    {m.status}
                    {m.error && <p className="text-xs text-destructive">{m.error}</p>}
                  </TableCell>
                  <TableCell className="text-sm">{m.dlr_status || "—"}</TableCell>
                  <TableCell>
                    <PorStatus por={m.por} />
                  </TableCell>
                  <TableCell className="text-sm">
                    {m.campaign_id ? (
                      <Link href={`/campaigns/view/?id=${m.campaign_id}`} className="text-primary hover:underline" onClick={(e) => e.stopPropagation()}>
                        Open
                      </Link>
                    ) : (
                      "—"
                    )}
                  </TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>
      <Dialog open={!!open} onOpenChange={(o) => !o && setOpen(null)}>
        <DialogContent className="max-h-[90vh] max-w-3xl overflow-y-auto">
          <DialogHeader>
            <DialogTitle>Message</DialogTitle>
          </DialogHeader>
          {open && <MessageDetail message={open} />}
        </DialogContent>
      </Dialog>
    </>
  )
}
