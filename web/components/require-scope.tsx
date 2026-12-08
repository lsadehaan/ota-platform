"use client"

import React from "react"
import { useAuth } from "@/lib/auth"
import type { Scope } from "@/lib/types"

/** Renders children only when the signed-in key has the scope; otherwise a plain note. */
export function RequireScope({ scope, children }: { scope: Scope; children: React.ReactNode }) {
  const { can, me } = useAuth()
  if (can(scope)) return <>{children}</>
  return (
    <div className="rounded-md border bg-muted/40 p-4 text-sm text-muted-foreground">
      This page needs a key with the <strong>{scope}</strong> scope. You are signed in with{" "}
      <strong>{me?.name}</strong> ({me?.scope}).
    </div>
  )
}
