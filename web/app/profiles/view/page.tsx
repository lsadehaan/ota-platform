"use client"

import React, { Suspense, useEffect, useState } from "react"
import Link from "next/link"
import { useRouter, useSearchParams } from "next/navigation"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Pencil, Plus, Trash2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { BackLink, DefinitionList, ErrorBox, Loading, Notice, PageHeader } from "@/components/common"
import {
  ApplicationFieldsForm,
  applicationProblems,
  applicationSummary,
  DEFAULT_APPLICATION,
  normalizeApplication,
  ProfileFieldsForm,
  profileProblems,
} from "@/components/profile-forms"
import { profilesAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { formatDateTime } from "@/lib/format"
import type { Application, ApplicationFields, Profile, ProfileFields } from "@/lib/types"

function pickApp(a: Application): ApplicationFields {
  const out = { ...DEFAULT_APPLICATION }
  for (const k of Object.keys(DEFAULT_APPLICATION) as (keyof ApplicationFields)[]) {
    if (a[k] !== undefined && a[k] !== null) (out as Record<string, unknown>)[k] = a[k]
  }
  return out
}

function AppDialog({
  profileId,
  editing,
  onClose,
}: {
  profileId: string
  editing: Application | "new" | null
  onClose: () => void
}) {
  const qc = useQueryClient()
  const [value, setValue] = useState<ApplicationFields>(DEFAULT_APPLICATION)
  const [tried, setTried] = useState(false)
  useEffect(() => {
    setTried(false)
    setValue(editing && editing !== "new" ? pickApp(editing) : DEFAULT_APPLICATION)
  }, [editing])
  const errors = applicationProblems(value)
  const save = useMutation({
    mutationFn: () => {
      const body = normalizeApplication(value)
      return editing && editing !== "new"
        ? profilesAPI.updateApplication(profileId, editing.id, body)
        : profilesAPI.createApplication(profileId, body)
    },
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["profile", profileId] })
      qc.invalidateQueries({ queryKey: ["profiles"] })
      onClose()
    },
  })
  return (
    <Dialog open={!!editing} onOpenChange={(o) => !o && onClose()}>
      <DialogContent className="max-h-[90vh] max-w-3xl overflow-y-auto">
        <DialogHeader>
          <DialogTitle>{editing === "new" ? "Add application" : "Edit application"}</DialogTitle>
        </DialogHeader>
        <ApplicationFieldsForm value={value} onChange={setValue} errors={tried ? errors : {}} />
        <ErrorBox error={save.error} />
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            Cancel
          </Button>
          <Button
            disabled={save.isPending}
            onClick={() => {
              setTried(true)
              if (Object.keys(errors).length === 0) save.mutate()
            }}
          >
            Save
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

function ProfileEditor({ profile }: { profile: Profile }) {
  const qc = useQueryClient()
  const { can } = useAuth()
  const [value, setValue] = useState<ProfileFields>({
    name: profile.name,
    pid: profile.pid,
    dcs: profile.dcs,
    buffer_size: profile.buffer_size,
    max_concat_sms: profile.max_concat_sms,
  })
  const [tried, setTried] = useState(false)
  const [saved, setSaved] = useState(false)
  const errors = profileProblems(value)
  const save = useMutation({
    mutationFn: () => profilesAPI.update(profile.id, { ...value, name: value.name.trim() }),
    onSuccess: () => {
      setSaved(true)
      qc.invalidateQueries({ queryKey: ["profile", profile.id] })
      qc.invalidateQueries({ queryKey: ["profiles"] })
    },
  })
  if (!can("admin")) {
    return (
      <DefinitionList
        items={[
          ["PID", profile.pid],
          ["DCS", profile.dcs],
          ["Buffer size", `${profile.buffer_size} bytes`],
          ["Most SMS per message", profile.max_concat_sms],
          ["Created", formatDateTime(profile.created_at)],
        ]}
      />
    )
  }
  return (
    <div className="space-y-4">
      <ProfileFieldsForm
        value={value}
        onChange={(v) => {
          setValue(v)
          setSaved(false)
        }}
        errors={tried ? errors : {}}
      />
      <ErrorBox error={save.error} />
      <div className="flex items-center gap-3">
        <Button
          disabled={save.isPending}
          onClick={() => {
            setTried(true)
            if (Object.keys(errors).length === 0) save.mutate()
          }}
        >
          Save profile
        </Button>
        {saved && <span className="text-sm text-muted-foreground">Saved.</span>}
      </div>
    </div>
  )
}

function ProfileView({ id }: { id: string }) {
  const router = useRouter()
  const qc = useQueryClient()
  const { can } = useAuth()
  const [editing, setEditing] = useState<Application | "new" | null>(null)
  const q = useQuery({ queryKey: ["profile", id], queryFn: () => profilesAPI.get(id) })
  const delApp = useMutation({
    mutationFn: (appId: string) => profilesAPI.deleteApplication(id, appId),
    onSettled: () => qc.invalidateQueries({ queryKey: ["profile", id] }),
  })
  const delProfile = useMutation({
    mutationFn: () => profilesAPI.delete(id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["profiles"] })
      router.push("/profiles/")
    },
  })

  if (q.isLoading) return <Loading />
  if (q.error) return <ErrorBox error={q.error} />
  const p = q.data!

  return (
    <div className="max-w-5xl space-y-6">
      <PageHeader
        back={<BackLink href="/profiles/">Profiles</BackLink>}
        title={p.name}
        description={
          <>
            Used by {p.card_count} card{p.card_count === 1 ? "" : "s"}.{" "}
            <Link href={`/cards/?profile_id=${p.id}`} className="text-primary hover:underline">
              Show them
            </Link>
          </>
        }
        actions={
          can("admin") && (
            <Button
              variant="outline"
              disabled={delProfile.isPending}
              onClick={() => {
                if (window.confirm(`Delete the profile "${p.name}"? This only works when no card uses it.`)) delProfile.mutate()
              }}
            >
              <Trash2 className="mr-2 h-4 w-4" /> Delete profile
            </Button>
          )
        }
      />
      <ErrorBox error={delProfile.error} />
      <Card>
        <CardHeader>
          <CardTitle className="text-base">SMS settings</CardTitle>
        </CardHeader>
        <CardContent>
          <ProfileEditor key={p.id} profile={p} />
        </CardContent>
      </Card>
      <Card>
        <CardHeader className="flex flex-row items-start justify-between space-y-0">
          <div>
            <CardTitle className="text-base">Applications</CardTitle>
            <CardDescription>TAR: which application on the SIM receives the command. Each has its own keys and checks.</CardDescription>
          </div>
          {can("admin") && (
            <Button size="sm" onClick={() => setEditing("new")}>
              <Plus className="mr-2 h-4 w-4" /> Add application
            </Button>
          )}
        </CardHeader>
        <CardContent className="space-y-3">
          <ErrorBox error={delApp.error} />
          {p.applications.length === 0 ? (
            <Notice>No applications. A campaign needs at least one.</Notice>
          ) : (
            <div className="rounded-md border">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Name</TableHead>
                    <TableHead>TAR</TableHead>
                    <TableHead>Key sets (KIc/KID)</TableHead>
                    <TableHead>Settings</TableHead>
                    <TableHead />
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {p.applications.map((a) => (
                    <TableRow key={a.id}>
                      <TableCell className="font-medium">{a.name}</TableCell>
                      <TableCell className="font-mono text-xs">{a.tar}</TableCell>
                      <TableCell className="tabular-nums">
                        {a.kic_keyset_id} / {a.kid_keyset_id}
                      </TableCell>
                      <TableCell className="text-xs text-muted-foreground">{applicationSummary(a)}</TableCell>
                      <TableCell className="whitespace-nowrap text-right">
                        {can("admin") && (
                          <>
                            <Button variant="ghost" size="sm" onClick={() => setEditing(a)} aria-label={`Edit ${a.name}`}>
                              <Pencil className="h-4 w-4" />
                            </Button>
                            <Button
                              variant="ghost"
                              size="sm"
                              aria-label={`Delete ${a.name}`}
                              onClick={() => {
                                if (window.confirm(`Delete the application "${a.name}" (TAR ${a.tar})?`)) delApp.mutate(a.id)
                              }}
                            >
                              <Trash2 className="h-4 w-4" />
                            </Button>
                          </>
                        )}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </div>
          )}
        </CardContent>
      </Card>
      <AppDialog profileId={p.id} editing={editing} onClose={() => setEditing(null)} />
    </div>
  )
}

function Inner() {
  const id = useSearchParams().get("id")
  if (!id) return <Notice>No profile chosen.</Notice>
  return <ProfileView id={id} />
}

export default function ProfileViewPage() {
  return (
    <Suspense fallback={<Loading />}>
      <Inner />
    </Suspense>
  )
}
