"use client"

import React, { useState } from "react"
import Link from "next/link"
import { Check, ChevronLeft, ChevronRight, Copy } from "lucide-react"
import { Button } from "@/components/ui/button"
import { cn } from "@/lib/utils"
import { errorText } from "@/lib/api"
import { spacedHex, TONE_CLASS, type Tone } from "@/lib/format"
import { useConfig } from "@/lib/config"

export function PageHeader({
  title,
  description,
  actions,
  back,
  kicker,
}: {
  /** The page's name in the kicker (PRODUCT · PAGE); the title is often an object's name. */
  kicker?: string
  title: React.ReactNode
  description?: React.ReactNode
  actions?: React.ReactNode
  back?: React.ReactNode
}) {
  const config = useConfig()
  return (
    <div className="mb-6 space-y-2">
      {back}
      <div className="flex flex-wrap items-end justify-between gap-6">
        <div className="flex min-w-0 flex-col gap-1.5">
          <span className="kicker">
            {config.product_name}
            {kicker ? ` · ${kicker}` : ""}
          </span>
          <h1 className="font-display text-[32px] font-semibold leading-tight tracking-[-0.01em] [overflow-wrap:anywhere]">{title}</h1>
          {description && <p className="max-w-[820px] text-[length:var(--fs-lede)] text-muted-foreground">{description}</p>}
        </div>
        {actions && <div className="flex flex-wrap items-center gap-2">{actions}</div>}
      </div>
    </div>
  )
}

export function StatusPill({ tone, children, className }: { tone: Tone; children: React.ReactNode; className?: string }) {
  return (
    <span className={cn("inline-flex items-center whitespace-nowrap rounded-full border px-2.5 py-0.5 font-mono text-[length:var(--fs-tiny)] font-medium", TONE_CLASS[tone], className)}>
      {children}
    </span>
  )
}

export function ErrorBox({ error, className }: { error: unknown; className?: string }) {
  if (!error) return null
  return (
    <div role="alert" className={cn("rounded-md border border-crit bg-crit-bg p-3 text-sm text-crit-text", className)}>
      {typeof error === "string" ? error : errorText(error)}
    </div>
  )
}

export function Notice({ children, className }: { children: React.ReactNode; className?: string }) {
  return <div className={cn("rounded-md border bg-muted/40 p-3 text-sm text-muted-foreground", className)}>{children}</div>
}

export function FieldError({ id, message }: { id?: string; message?: string | null }) {
  if (!message) return null
  return (
    <p id={id} className="text-xs text-destructive">
      {message}
    </p>
  )
}

export function Help({ children, id }: { children: React.ReactNode; id?: string }) {
  return (
    <p id={id} className="text-xs text-muted-foreground">
      {children}
    </p>
  )
}

export function CopyButton({ value, label = "Copy" }: { value: string; label?: string }) {
  const [copied, setCopied] = useState(false)
  async function copy() {
    try {
      await navigator.clipboard.writeText(value)
    } catch {
      const t = document.createElement("textarea")
      t.value = value
      document.body.appendChild(t)
      t.select()
      document.execCommand("copy")
      t.remove()
    }
    setCopied(true)
    setTimeout(() => setCopied(false), 1500)
  }
  return (
    <Button type="button" variant="ghost" size="icon" className="h-7 w-7 shrink-0" onClick={copy} aria-label={label}>
      {copied ? <Check className="h-3.5 w-3.5 text-ok" /> : <Copy className="h-3.5 w-3.5" />}
    </Button>
  )
}

/** Hex shown byte by byte, with copy. */
export function Hex({ value, empty = "—", className }: { value?: string | null; empty?: string; className?: string }) {
  if (!value) return <span className="text-muted-foreground">{empty}</span>
  return (
    <div className={cn("flex items-start gap-1", className)}>
      <code className="flex-1 break-all rounded bg-muted px-2 py-1 font-mono text-xs">{spacedHex(value)}</code>
      <CopyButton value={value} label="Copy hex" />
    </div>
  )
}

export function DefinitionList({ items }: { items: [React.ReactNode, React.ReactNode][] }) {
  return (
    <dl className="grid grid-cols-[minmax(8rem,max-content)_1fr] gap-x-4 gap-y-2 text-sm">
      {items.map(([k, v], i) => (
        <React.Fragment key={i}>
          <dt className="text-muted-foreground">{k}</dt>
          <dd className="min-w-0">{v}</dd>
        </React.Fragment>
      ))}
    </dl>
  )
}

export function Pager({
  page,
  totalPages,
  total,
  onChange,
}: {
  page: number
  totalPages: number
  total: number
  onChange: (p: number) => void
}) {
  if (totalPages <= 1) return <p className="text-xs text-muted-foreground">{total} in total</p>
  return (
    <div className="flex items-center justify-between text-sm">
      <span className="text-muted-foreground">
        Page {page} of {totalPages} · {total} in total
      </span>
      <div className="flex gap-2">
        <Button variant="outline" size="sm" disabled={page <= 1} onClick={() => onChange(page - 1)}>
          <ChevronLeft className="mr-1 h-4 w-4" /> Previous
        </Button>
        <Button variant="outline" size="sm" disabled={page >= totalPages} onClick={() => onChange(page + 1)}>
          Next <ChevronRight className="ml-1 h-4 w-4" />
        </Button>
      </div>
    </div>
  )
}

export function Steps({ steps, current }: { steps: string[]; current: number }) {
  return (
    <nav aria-label="Steps" className="mb-6">
      <ol className="flex flex-wrap items-center gap-2 text-sm">
        {steps.map((label, i) => {
          const n = i + 1
          const state = n < current ? "done" : n === current ? "current" : "todo"
          return (
            <li key={label} className="flex items-center gap-2">
              <span
                aria-current={state === "current" ? "step" : undefined}
                className={cn(
                  "flex h-7 w-7 items-center justify-center rounded-full border text-xs font-semibold",
                  state === "done" && "border-primary bg-primary text-primary-foreground",
                  state === "current" && "border-primary text-primary",
                  state === "todo" && "text-muted-foreground"
                )}
              >
                {state === "done" ? <Check className="h-3.5 w-3.5" /> : n}
              </span>
              <span className={cn(state === "current" ? "font-medium" : "text-muted-foreground")}>{label}</span>
              {n < steps.length && <span className="mx-1 h-px w-6 bg-border" aria-hidden />}
            </li>
          )
        })}
      </ol>
    </nav>
  )
}

/** Native select styled like the inputs; keyboard and screen-reader friendly. */
export const NativeSelect = React.forwardRef<HTMLSelectElement, React.SelectHTMLAttributes<HTMLSelectElement>>(
  function NativeSelect({ className, children, ...props }, ref) {
    return (
      <select
        ref={ref}
        className={cn(
          "flex h-9 w-full rounded-md border border-input bg-well px-3 py-1.5 text-sm text-foreground focus-visible:border-info focus-visible:shadow-none disabled:cursor-not-allowed disabled:opacity-50",
          className
        )}
        {...props}
      >
        {children}
      </select>
    )
  }
)

export function Loading({ label = "Loading" }: { label?: string }) {
  return <p className="py-6 text-sm text-muted-foreground">{label}</p>
}

export function BackLink({ href, children }: { href: string; children: React.ReactNode }) {
  return (
    <Link href={href} className="inline-flex items-center text-sm text-muted-foreground hover:text-foreground">
      <ChevronLeft className="mr-1 h-4 w-4" />
      {children}
    </Link>
  )
}
