"use client"

import React from "react"
import { useAuth } from "@/lib/auth"
import { ROLE_LABEL } from "@/lib/format"
import type { Permission } from "@/lib/types"

const NEEDS: Record<Permission, string> = {
  read: "a signed-in role",
  operate: "the operator or admin role",
  keys: "the key custodian or admin role",
  admin: "the admin role",
}

/** Renders children only when the signed-in role has the permission; otherwise a plain note. */
export function RequirePermission({ need, children }: { need: Permission; children: React.ReactNode }) {
  const { can, me } = useAuth()
  if (can(need)) return <>{children}</>
  return (
    <div className="rounded-md border bg-muted/40 p-4 text-sm text-muted-foreground">
      This page needs {NEEDS[need]}. You are signed in as <strong>{me?.name}</strong> ({me ? ROLE_LABEL[me.role] : "no role"}).
    </div>
  )
}
