"use client"

import React, { useEffect, useState } from "react"
import Link from "next/link"
import { usePathname } from "next/navigation"
import { QueryClient, QueryClientProvider, useQuery } from "@tanstack/react-query"
import {
  Activity,
  CreditCard,
  Cpu,
  FileBox,
  FileCode,
  Globe2,
  KeyRound,
  RadioTower,
  LayoutDashboard,
  LogOut,
  MessageSquare,
  Network,
  Rocket,
  RotateCw,
  ScrollText,
  Settings,
  Shield,
  Users,
} from "lucide-react"
import { Button } from "@/components/ui/button"
import { scp81API } from "@/lib/api"
import { AuthProvider, useAuth } from "@/lib/auth"
import { ConfigProvider, useConfig } from "@/lib/config"
import { cn } from "@/lib/utils"
import { isEmbedded } from "@/lib/embedded"
import { ChangePassword, FirstAdmin, SignIn } from "@/components/sign-in"
import { ROLE_LABEL } from "@/lib/format"
import type { Permission } from "@/lib/types"

interface NavItem {
  label: string
  href: string
  icon: React.ComponentType<{ className?: string }>
  need?: Permission
  simView?: boolean
  /** Only when SCP81 is set up on this engine. */
  scp81?: boolean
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
  { label: "Key imports", href: "/key-imports/", icon: KeyRound, need: "keys" },
  { label: "Key rotation", href: "/key-rotations/", icon: RotateCw, need: "keys" },
  { label: "Messages", href: "/monitoring/messages/", icon: MessageSquare },
  { label: "SCP81 sessions", href: "/scp81/", icon: Network, scp81: true },
  { label: "SMSC link", href: "/smsc/", icon: RadioTower },
  { label: "System", href: "/monitoring/health/", icon: Activity },
  { label: "Settings", href: "/settings/", icon: Settings, need: "admin" },
  { label: "Users and API keys", href: "/access/", icon: Users, need: "admin" },
  { label: "Audit trail", href: "/audit/", icon: ScrollText, need: "admin" },
]

function Sidebar() {
  const pathname = usePathname() || "/"
  const { can } = useAuth()
  const config = useConfig()
  const scp81 = useQuery({ queryKey: ["scp81"], queryFn: scp81API.status })
  const scp81On = scp81.data?.enabled === true

  const items = NAV.filter((i) => (!i.need || can(i.need)) && (!i.simView || config.simViewBase) && (!i.scp81 || scp81On))

  function isActive(href: string) {
    if (href === "/") return pathname === "/"
    return pathname.startsWith(href) || pathname + "/" === href
  }

  return (
    <aside className="fixed left-0 top-0 z-40 flex h-screen w-60 flex-col gap-4 overflow-y-auto border-r bg-background/90 px-3.5 py-5 backdrop-blur-sm">
      <div className="flex flex-col gap-2 px-2">
        <Link href="/" className="font-display text-[15px] font-semibold text-foreground">
          {config.product_name}
        </Link>
        <span className="text-xs tracking-(--ls-label) text-muted-foreground">IDNTEQ</span>
        {config.lab && <LabBadge />}
      </div>
      <nav aria-label="Main" className="flex flex-col gap-0.5">
        {items.map((item) => {
          const Icon = item.icon
          const active = isActive(item.href)
          return (
            <Link
              key={item.href}
              href={item.href}
              aria-current={active ? "page" : undefined}
              className={cn(
                "flex items-center gap-3 rounded-md border px-2.5 py-[7px] text-sm transition-colors",
                active ? "border-line2 bg-accent text-info" : "border-transparent text-muted-foreground hover:bg-well hover:text-foreground"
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

/** LAB in the rail of a lab system, as in every IDNTEQ product. */
function LabBadge() {
  return (
    <span className="w-fit rounded border border-warn bg-warn-bg px-2 py-px font-mono text-[10px] font-semibold tracking-(--ls-label) text-warn" title="Lab system">
      LAB
    </span>
  )
}

function TopBar() {
  const { me, signOut } = useAuth()
  return (
    <header className="sticky top-0 z-30 flex h-14 items-center justify-end gap-3 border-b bg-background/90 px-8 backdrop-blur-sm">
      {me && (
        <>
          <span className="text-sm">
            <span className="font-medium">{me.display_name || me.name}</span>
            {me.kind === "key" && <span className="text-muted-foreground"> (API key)</span>}
            {me.kind === "console" && <span className="text-muted-foreground"> (IDNTEQ console)</span>}
          </span>
          <span className="rounded-full border border-line2 px-2 py-0.5 font-mono text-(length:--fs-tiny) text-muted-foreground" title="What you may do">
            {ROLE_LABEL[me.role]}
          </span>
          {me.kind === "user" && (
            <>
              <Link href="/account/" className="text-sm text-muted-foreground hover:text-foreground">
                Password
              </Link>
              <Button variant="ghost" size="sm" onClick={() => void signOut()}>
                <LogOut className="mr-2 h-4 w-4" />
                Sign out
              </Button>
            </>
          )}
        </>
      )}
    </header>
  )
}

function Gate({ children }: { children: React.ReactNode }) {
  const { state } = useAuth()
  const config = useConfig()
  const [embedded, setEmbedded] = useState(false)
  useEffect(() => setEmbedded(isEmbedded()), [])
  if (state.status === "loading") {
    return <div className="flex min-h-screen items-center justify-center text-sm text-muted-foreground">Loading</div>
  }
  if (state.status === "signed-out") {
    return state.setup ? <FirstAdmin /> : <SignIn reason={state.reason} />
  }
  if (state.me.must_change_password) {
    return <ChangePassword forced />
  }
  if (embedded) {
    return (
      <main className="relative p-8">
        {config.lab && (
          <div className="absolute right-8 top-3">
            <LabBadge />
          </div>
        )}
        {children}
      </main>
    )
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
