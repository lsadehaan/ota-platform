"use client"

import React, { Suspense, useState } from "react"
import { useRouter, useSearchParams } from "next/navigation"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Trash2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Card, CardContent } from "@/components/ui/card"
import { BackLink, ErrorBox, Loading, Notice, PageHeader } from "@/components/common"
import { ScriptForm, type ScriptValues } from "@/components/script-form"
import { scriptsAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { formatDateTime } from "@/lib/format"

function ScriptView({ id }: { id: string }) {
  const router = useRouter()
  const qc = useQueryClient()
  const { can } = useAuth()
  const [saved, setSaved] = useState(false)
  const q = useQuery({ queryKey: ["script", id], queryFn: () => scriptsAPI.get(id) })
  const save = useMutation({
    mutationFn: (v: ScriptValues) =>
      scriptsAPI.update(id, { name: v.name.trim(), description: v.description.trim(), target_tar: v.target_tar, commands: v.commands }),
    onSuccess: () => {
      setSaved(true)
      qc.invalidateQueries({ queryKey: ["scripts"] })
      qc.invalidateQueries({ queryKey: ["script", id] })
    },
  })
  const del = useMutation({
    mutationFn: () => scriptsAPI.delete(id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["scripts"] })
      router.push("/scripts/")
    },
  })

  if (q.isLoading) return <Loading />
  if (q.error) return <ErrorBox error={q.error} />
  const s = q.data!
  return (
    <div className="max-w-3xl space-y-4">
      <PageHeader
        kicker="Script"
        back={<BackLink href="/scripts/">Scripts</BackLink>}
        title={s.name}
        description={`${s.command_count} command${s.command_count === 1 ? "" : "s"} · version ${s.version} · changed ${formatDateTime(s.updated_at)}${
          s.updated_by ? ` by ${s.updated_by}` : ""
        }`}
        actions={
          can("operate") && (
            <Button
              variant="outline"
              disabled={del.isPending}
              onClick={() => {
                if (window.confirm(`Delete the script "${s.name}"?`)) del.mutate()
              }}
            >
              <Trash2 className="mr-2 h-4 w-4" /> Delete
            </Button>
          )
        }
      />
      <ErrorBox error={del.error} />
      <Card>
        <CardContent className="pt-6">
          <ScriptForm
            key={s.id}
            initial={{ name: s.name, description: s.description ?? "", target_tar: s.target_tar, commands: s.commands }}
            readOnly={!can("operate")}
            submitLabel="Save changes"
            pending={save.isPending}
            error={save.error}
            onSubmit={(v) => {
              setSaved(false)
              save.mutate(v)
            }}
          />
          {saved && <p className="mt-2 text-sm text-muted-foreground">Saved.</p>}
        </CardContent>
      </Card>
      <Versions id={id} current={s.version} />
    </div>
  )
}

function Versions({ id, current }: { id: string; current: number }) {
  const v = useQuery({ queryKey: ["script-versions", id, current], queryFn: () => scriptsAPI.versions(id) })
  const [open, setOpen] = useState<number | null>(null)
  return (
    <Card>
      <CardContent className="space-y-2 pt-6">
        <p className="text-sm font-medium">Versions</p>
        <ErrorBox error={v.error} />
        <ul className="divide-y rounded-md border text-sm">
          {(v.data ?? []).map((x) => (
            <li key={x.version} className="p-2">
              <button type="button" className="flex w-full justify-between text-left" onClick={() => setOpen(open === x.version ? null : x.version)}>
                <span>
                  Version {x.version}
                  {x.version === current ? " (current)" : ""}
                </span>
                <span className="text-muted-foreground">
                  {formatDateTime(x.saved_at)}
                  {x.saved_by ? ` by ${x.saved_by}` : ""}
                </span>
              </button>
              {open === x.version && (
                <pre className="mt-2 overflow-auto rounded bg-muted p-2 font-mono text-xs">
                  TAR {x.target_tar}
                  {"\n"}
                  {x.commands}
                </pre>
              )}
            </li>
          ))}
        </ul>
      </CardContent>
    </Card>
  )
}

function Inner() {
  const id = useSearchParams().get("id")
  if (!id) return <Notice>No script chosen.</Notice>
  return <ScriptView id={id} />
}

export default function ScriptViewPage() {
  return (
    <Suspense fallback={<Loading />}>
      <Inner />
    </Suspense>
  )
}
