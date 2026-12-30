"use client"

import React, { Suspense, useState } from "react"
import { useSearchParams } from "next/navigation"
import { useQuery } from "@tanstack/react-query"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { ErrorBox, Loading, NativeSelect, PageHeader, Pager } from "@/components/common"
import { MessagesTable } from "@/components/messages-table"
import { messagesAPI } from "@/lib/api"
import { useConfig } from "@/lib/config"

function Messages() {
  const config = useConfig()
  const params = useSearchParams()
  const [direction, setDirection] = useState("")
  const [msisdn, setMsisdn] = useState("")
  const [campaignId, setCampaignId] = useState(params.get("campaign_id") ?? "")
  const [page, setPage] = useState(1)

  const validCampaign = !campaignId || /^[0-9a-f-]{36}$/i.test(campaignId.trim())
  const q = useQuery({
    queryKey: ["messages", "all", { direction, msisdn, campaignId, page }],
    queryFn: () =>
      messagesAPI.list({ direction, msisdn: msisdn.trim(), campaign_id: campaignId.trim(), page, page_size: 50 }),
    enabled: validCampaign,
    refetchInterval: 5000,
  })

  return (
    <div>
      <PageHeader
        title="Messages"
        description={`SMS sent to cards (MT) and received from them (MO), newest first. Without a campaign: the last 30 days. Select one for the packet and the decoded PoR. ${
          config.message_retention_days ? `Kept for ${config.message_retention_days} days.` : "Kept until removed."
        }`}
      />
      <div className="mb-4 flex flex-wrap items-end gap-3">
        <div className="space-y-1.5">
          <Label htmlFor="f-dir">Direction</Label>
          <NativeSelect
            id="f-dir"
            className="w-44"
            value={direction}
            onChange={(e) => {
              setDirection(e.target.value)
              setPage(1)
            }}
          >
            <option value="">Both</option>
            <option value="MT">To card (MT)</option>
            <option value="MO">From card (MO)</option>
          </NativeSelect>
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="f-msisdn">MSISDN</Label>
          <Input
            id="f-msisdn"
            className="w-48 font-mono"
            value={msisdn}
            onChange={(e) => {
              setMsisdn(e.target.value)
              setPage(1)
            }}
          />
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="f-campaign">Campaign id</Label>
          <Input
            id="f-campaign"
            className="w-80 font-mono text-xs"
            value={campaignId}
            onChange={(e) => {
              setCampaignId(e.target.value)
              setPage(1)
            }}
          />
        </div>
      </div>
      {!validCampaign && <ErrorBox className="mb-4" error="A campaign id looks like 0b6c1f9e-...: 36 characters." />}
      <ErrorBox className="mb-4" error={q.error} />
      <MessagesTable messages={q.data?.data ?? []} loading={q.isLoading && validCampaign} />
      {q.data && (
        <div className="mt-3">
          <Pager page={q.data.page} totalPages={q.data.total_pages} total={q.data.total} onChange={setPage} />
        </div>
      )}
    </div>
  )
}

export default function MessagesPage() {
  return (
    <Suspense fallback={<Loading />}>
      <Messages />
    </Suspense>
  )
}
