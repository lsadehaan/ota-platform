"use client"

import React, { useState } from "react"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { DefinitionList, PageHeader } from "@/components/common"
import { ChangePassword } from "@/components/sign-in"
import { useAuth } from "@/lib/auth"
import { ROLE_HELP, ROLE_LABEL } from "@/lib/format"

export default function AccountPage() {
  const { me } = useAuth()
  const [done, setDone] = useState(false)
  if (!me) return null
  return (
    <div className="max-w-2xl space-y-6">
      <PageHeader title="Your account" />
      <Card>
        <CardContent className="pt-6">
          <DefinitionList
            items={[
              ["User name", me.name],
              ["Full name", me.display_name || "—"],
              ["Role", `${ROLE_LABEL[me.role]}: ${ROLE_HELP[me.role]}`],
            ]}
          />
        </CardContent>
      </Card>
      {me.kind === "user" && (
        <Card>
          <CardHeader>
            <CardTitle className="text-base">Password</CardTitle>
            <CardDescription>Changing it signs you out on every other browser.</CardDescription>
          </CardHeader>
          <CardContent>
            {done ? <p className="text-sm">Your password is changed.</p> : <ChangePassword onDone={() => setDone(true)} />}
          </CardContent>
        </Card>
      )}
    </div>
  )
}
