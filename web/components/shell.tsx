"use client"

import React, { useEffect, useState } from "react"
import Link from "next/link"
import { usePathname } from "next/navigation"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import {
  Activity,
  CreditCard,
  Cpu,
  FileBox,
  FileCode,
  Globe2,
  KeyRound,
  LayoutDashboard,
  LogOut,
  MessageSquare,
  Rocket,
  Shield,
} from "lucide-react"
import { Button } from "@/components/ui/button"
import { AuthProvider, useAuth } from "@/lib/auth"
import { ConfigProvider, useConfig } from "@/lib/config"
import { cn } from "@/lib/utils"
import { isEmbedded } from "@/lib/embedded"
import { SignIn } from "@/components/sign-in"
import type { Scope } from "@/lib/types"

interface NavItem {
  label: string
  href: string
  icon: React.ComponentType<{ className?: string }>
  scope?: Scope
  simView?: boolean
}

const NAV: NavItem[] = [
  { label: "Dashboard", href: "/", icon: LayoutDashboard },
  { label: "Campaigns", href: "/campaigns/", icon: Rocket },
  { label: "Campaign globe", href: "/globe/", icon: Globe2 },
  { label: "Cards", href: "/cards/", icon: CreditCard },
  { label: "SIM view", href: "/sim/", icon: Cpu, simView: true },
  { label: "Profiles", href: "/profiles/", icon: Shield },
  { label: "Scripts", href: "/scripts/", icon: FileCode },
  { label: "CAP files", href: "/caps/", icon: FileBox },
  { label: "Messages", href: "/monitoring/messages/", icon: MessageSquare },
  { label: "System", href: "/monitoring/health/", icon: Activity },
  { label: "API keys", href: "/keys/", icon: KeyRound, scope: "admin" },
]

function Sidebar() {
  const pathname = usePathname() || "/"
  const { can } = useAuth()
  const config = useConfig()

  const items = NAV.filter((i) => (!i.scope || can(i.scope)) && (!i.simView || config.simViewBase))

  function isActive(href: string) {
    if (href === "/") return pathname === "/"
    return pathname.startsWith(href) || pathname + "/" === href
  }

  return (
    <aside className="fixed left-0 top-0 z-40 h-screen w-60 border-r bg-card">
      <div className="flex h-14 items-center border-b px-5">
        <Link href="/" className="flex items-center gap-2 font-semibold">
          <span className="flex h-8 w-8 items-center justify-center rounded-md bg-primary text-xs font-bold text-primary-foreground">
            OTA
          </span>
          <span className="truncate">{config.product_name}</span>
        </Link>
      </div>
      <nav aria-label="Main" className="flex flex-col gap-1 p-3">
        {items.map((item) => {
          const Icon = item.icon
          const active = isActive(item.href)
          return (
            <Link
              key={item.href}
              href={item.href}
              aria-current={active ? "page" : undefined}
              className={cn(
                "flex items-center gap-3 rounded-md px-3 py-2 text-sm font-medium transition-colors",
                active ? "bg-primary text-primary-foreground" : "text-muted-foreground hover:bg-muted hover:text-foreground"
              )}
            >
              <Icon className="h-4 w-4" />
              {item.label}
            </Link>
          )
        })}
      </nav>
    </aside>
  )
}

function TopBar() {
  const { me, signOut } = useAuth()
  const config = useConfig()
  return (
    <header className="sticky top-0 z-30 flex h-14 items-center justify-end gap-3 border-b bg-background/95 px-8 backdrop-blur">
      {config.lab && (
        <span className="mr-auto rounded border border-amber-300 bg-amber-50 px-2 py-0.5 text-xs font-medium text-amber-800">
          Lab system
        </span>
      )}
      {me && (
        <>
          <span className="text-sm">
            <span className="text-muted-foreground">Signed in with key </span>
            <span className="font-medium">{me.name}</span>
          </span>
          <span className="rounded-full border px-2 py-0.5 text-xs font-medium" title="What this key may do">
            {me.scope}
          </span>
          <Button variant="ghost" size="sm" onClick={signOut}>
            <LogOut className="mr-2 h-4 w-4" />
            Sign out
          </Button>
        </>
      )}
    </header>
  )
}

function Gate({ children }: { children: React.ReactNode }) {
  const { state } = useAuth()
  const [embedded, setEmbedded] = useState(false)
  useEffect(() => setEmbedded(isEmbedded()), [])
  if (state.status === "loading") {
    return <div className="flex min-h-screen items-center justify-center text-sm text-muted-foreground">Loading</div>
  }
  if (state.status === "signed-out") {
    return <SignIn reason={state.reason} />
  }
  if (embedded) {
    return <main className="p-8">{children}</main>
  }
  return (
    <>
      <Sidebar />
      <div className="pl-60">
        <TopBar />
        <main className="p-8">{children}</main>
      </div>
    </>
  )
}

export function AppShell({ children }: { children: React.ReactNode }) {
  const [queryClient] = useState(
    () =>
      new QueryClient({
        defaultOptions: {
          queries: { staleTime: 10_000, retry: (count, err: any) => count < 1 && !(err?.status >= 400 && err?.status < 500) },
        },
      })
  )
  return (
    <QueryClientProvider client={queryClient}>
      <ConfigProvider>
        <AuthProvider>
          <Gate>{children}</Gate>
        </AuthProvider>
      </ConfigProvider>
    </QueryClientProvider>
  )
}
