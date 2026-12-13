"use client"

import React from "react"
import { useRouter } from "next/navigation"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { Card, CardContent } from "@/components/ui/card"
import { BackLink, PageHeader } from "@/components/common"
import { RequirePermission } from "@/components/require-permission"
import { ScriptForm, type ScriptValues } from "@/components/script-form"
import { scriptsAPI } from "@/lib/api"

function NewScript() {
  const router = useRouter()
  const qc = useQueryClient()
  const create = useMutation({
    mutationFn: (v: ScriptValues) =>
      scriptsAPI.create({ name: v.name.trim(), description: v.description.trim() || undefined, target_tar: v.target_tar, commands: v.commands }),
    onSuccess: (s) => {
      qc.invalidateQueries({ queryKey: ["scripts"] })
      router.push(`/scripts/view/?id=${s.id}`)
    },
  })
  return (
    <div className="max-w-3xl">
      <PageHeader back={<BackLink href="/scripts/">Scripts</BackLink>} title="New script" />
      <Card>
        <CardContent className="pt-6">
          <ScriptForm
            initial={{ name: "", description: "", target_tar: "", commands: "" }}
            submitLabel="Save script"
            pending={create.isPending}
            error={create.error}
            onSubmit={(v) => create.mutate(v)}
          />
        </CardContent>
      </Card>
    </div>
  )
}

export default function NewScriptPage() {
  return (
    <RequirePermission need="operate">
      <NewScript />
    </RequirePermission>
  )
}
