"use client"

import React, { useState } from "react"
import { useRouter } from "next/navigation"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { BackLink, ErrorBox, NativeSelect, PageHeader } from "@/components/common"
import {
  ApplicationFieldsForm,
  applicationProblems,
  DEFAULT_APPLICATION,
  DEFAULT_PROFILE,
  normalizeApplication,
  ProfileFieldsForm,
  profileProblems,
} from "@/components/profile-forms"
import { RequirePermission } from "@/components/require-permission"
import { profilesAPI } from "@/lib/api"
import type { ApplicationFields, ProfileFields } from "@/lib/types"

function NewProfile() {
  const router = useRouter()
  const qc = useQueryClient()
  const presets = useQuery({ queryKey: ["presets"], queryFn: profilesAPI.presets, staleTime: 60_000 })
  const [profile, setProfile] = useState<ProfileFields>(DEFAULT_PROFILE)
  const [withApp, setWithApp] = useState(true)
  const [app, setApp] = useState<ApplicationFields>(DEFAULT_APPLICATION)
  const [tried, setTried] = useState(false)

  const pErr = profileProblems(profile)
  const aErr = withApp ? applicationProblems(app) : {}

  const create = useMutation({
    mutationFn: () =>
      profilesAPI.create({
        ...profile,
        name: profile.name.trim(),
        applications: withApp ? [normalizeApplication(app)] : [],
      }),
    onSuccess: (p) => {
      qc.invalidateQueries({ queryKey: ["profiles"] })
      router.push(`/profiles/view/?id=${p.id}`)
    },
  })

  return (
    <div className="max-w-4xl space-y-6">
      <PageHeader back={<BackLink href="/profiles/">Profiles</BackLink>} title="New profile" />
      {(presets.data?.length ?? 0) > 0 && (
        <Card>
          <CardHeader>
            <CardTitle className="text-base">Start from a preset</CardTitle>
            <CardDescription>Fills in the settings below. You can still change them.</CardDescription>
          </CardHeader>
          <CardContent>
            <NativeSelect
              aria-label="Preset"
              className="max-w-md"
              value=""
              onChange={(e) => {
                const p = presets.data?.find((x) => x.id === e.target.value)
                if (p) {
                  setProfile({ ...DEFAULT_PROFILE, ...p.profile })
                  setApp({ ...DEFAULT_APPLICATION, ...p.application })
                  setWithApp(true)
                }
              }}
            >
              <option value="">Choose a preset</option>
              {presets.data?.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.name} — {p.description}
                </option>
              ))}
            </NativeSelect>
          </CardContent>
        </Card>
      )}
      <Card>
        <CardHeader>
          <CardTitle className="text-base">Profile</CardTitle>
        </CardHeader>
        <CardContent>
          <ProfileFieldsForm value={profile} onChange={setProfile} errors={tried ? pErr : {}} />
        </CardContent>
      </Card>
      <Card>
        <CardHeader>
          <CardTitle className="text-base">First application</CardTitle>
          <CardDescription>An application is one TAR on the card with its security settings. You can add more later.</CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          <label className="flex items-center gap-2 text-sm">
            <input type="checkbox" className="h-4 w-4" checked={withApp} onChange={(e) => setWithApp(e.target.checked)} />
            Add an application now
          </label>
          {withApp && <ApplicationFieldsForm value={app} onChange={setApp} errors={tried ? aErr : {}} />}
        </CardContent>
      </Card>
      <ErrorBox error={create.error} />
      <Button
        onClick={() => {
          setTried(true)
          if (Object.keys(pErr).length === 0 && Object.keys(aErr).length === 0) create.mutate()
        }}
        disabled={create.isPending}
      >
        Create profile
      </Button>
    </div>
  )
}

export default function NewProfilePage() {
  return (
    <RequirePermission need="admin">
      <NewProfile />
    </RequirePermission>
  )
}
