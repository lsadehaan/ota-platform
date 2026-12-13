"use client"

import React, { useState } from "react"
import Link from "next/link"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Plus, Trash2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { BackLink, ErrorBox, FieldError, Help, Loading, NativeSelect, Notice, PageHeader } from "@/components/common"
import { CardPicker } from "@/components/card-picker"
import { cardGroupsAPI, profilesAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { cn } from "@/lib/utils"
import type { CardGroupRule, Card as SimCard } from "@/lib/types"

function RuleFields({ rule, onChange }: { rule: CardGroupRule; onChange: (r: CardGroupRule) => void }) {
  const profiles = useQuery({ queryKey: ["profiles"], queryFn: () => profilesAPI.list() })
  const set = (k: keyof CardGroupRule) => (e: React.ChangeEvent<HTMLInputElement | HTMLSelectElement>) => onChange({ ...rule, [k]: e.target.value })
  return (
    <div className="grid w-full gap-3 md:grid-cols-4">
      <div className="space-y-1.5">
        <Label htmlFor="r-from">ICCID from</Label>
        <Input id="r-from" inputMode="numeric" className="font-mono" value={rule.iccid_from ?? ""} onChange={set("iccid_from")} />
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="r-to">ICCID to</Label>
        <Input id="r-to" inputMode="numeric" className="font-mono" value={rule.iccid_to ?? ""} onChange={set("iccid_to")} />
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="r-imsi">IMSI starts with</Label>
        <Input id="r-imsi" inputMode="numeric" className="font-mono" value={rule.imsi_prefix ?? ""} onChange={set("imsi_prefix")} />
      </div>
      <div className="space-y-1.5">
        <Label htmlFor="r-profile">Profile</Label>
        <NativeSelect id="r-profile" value={rule.profile_id ?? ""} onChange={set("profile_id")}>
          <option value="">Any</option>
          {(profiles.data?.data ?? []).map((p) => (
            <option key={p.id} value={p.id}>
              {p.name}
            </option>
          ))}
        </NativeSelect>
      </div>
      <Help>Active cards that match all filled fields, at the time a campaign is created. An ICCID range compares ICCIDs of the same length.</Help>
    </div>
  )
}

/** The rule without empty fields. */
function cleanRule(r: CardGroupRule): CardGroupRule {
  return Object.fromEntries(Object.entries(r).filter(([, v]) => v && String(v).trim())) as CardGroupRule
}

function ruleText(r: CardGroupRule, profileName?: string): string {
  const parts: string[] = []
  if (r.iccid_from && r.iccid_to) parts.push(`ICCID ${r.iccid_from} to ${r.iccid_to}`)
  else if (r.iccid_from) parts.push(`ICCID from ${r.iccid_from}`)
  else if (r.iccid_to) parts.push(`ICCID up to ${r.iccid_to}`)
  if (r.imsi_prefix) parts.push(`IMSI starting ${r.imsi_prefix}`)
  if (r.profile_id) parts.push(`profile ${profileName ?? r.profile_id}`)
  return `Active cards with ${parts.join(" and ")}`
}

function NewGroup() {
  const qc = useQueryClient()
  const [name, setName] = useState("")
  const [description, setDescription] = useState("")
  const [byRule, setByRule] = useState(false)
  const [rule, setRule] = useState<CardGroupRule>({})
  const [tried, setTried] = useState(false)
  const create = useMutation({
    mutationFn: () =>
      cardGroupsAPI.create({ name: name.trim(), description: description.trim() || undefined, rule: byRule ? cleanRule(rule) : undefined }),
    onSuccess: () => {
      setName("")
      setDescription("")
      setRule({})
      setTried(false)
      qc.invalidateQueries({ queryKey: ["card-groups"] })
    },
  })
  const ruleEmpty = byRule && Object.keys(cleanRule(rule)).length === 0
  return (
    <form
      className="flex flex-wrap items-start gap-3"
      onSubmit={(e) => {
        e.preventDefault()
        setTried(true)
        if (name.trim() && !ruleEmpty) create.mutate()
      }}
    >
      <div className="w-56 space-y-1.5">
        <Label htmlFor="g-name">Name</Label>
        <Input id="g-name" value={name} onChange={(e) => setName(e.target.value)} />
        <FieldError message={tried && !name.trim() ? "Give the group a name." : null} />
      </div>
      <div className="w-80 space-y-1.5">
        <Label htmlFor="g-desc">Description (optional)</Label>
        <Input id="g-desc" value={description} onChange={(e) => setDescription(e.target.value)} />
      </div>
      <div className="w-56 space-y-1.5">
        <Label htmlFor="g-kind">Cards</Label>
        <NativeSelect id="g-kind" value={byRule ? "rule" : "list"} onChange={(e) => setByRule(e.target.value === "rule")}>
          <option value="list">Chosen one by one</option>
          <option value="rule">By rule</option>
        </NativeSelect>
      </div>
      <Button type="submit" className="mt-7" disabled={create.isPending}>
        <Plus className="mr-2 h-4 w-4" /> Create group
      </Button>
      {byRule && <RuleFields rule={rule} onChange={setRule} />}
      {byRule && <FieldError message={tried && ruleEmpty ? "Fill at least one field of the rule." : null} />}
      {create.error && <ErrorBox className="w-full" error={create.error} />}
    </form>
  )
}

function Members({ groupId }: { groupId: string }) {
  const qc = useQueryClient()
  const { can } = useAuth()
  const [adding, setAdding] = useState(false)
  const [chosen, setChosen] = useState<Map<string, SimCard>>(new Map())
  const g = useQuery({ queryKey: ["card-group", groupId], queryFn: () => cardGroupsAPI.get(groupId) })
  const refresh = () => {
    qc.invalidateQueries({ queryKey: ["card-group", groupId] })
    qc.invalidateQueries({ queryKey: ["card-groups"] })
  }
  const add = useMutation({
    mutationFn: () => cardGroupsAPI.addMembers(groupId, Array.from(chosen.keys())),
    onSuccess: () => {
      setAdding(false)
      setChosen(new Map())
      refresh()
    },
  })
  const remove = useMutation({ mutationFn: (cardId: string) => cardGroupsAPI.removeMembers(groupId, [cardId]), onSettled: refresh })

  if (g.isLoading) return <Loading />
  if (g.error) return <ErrorBox error={g.error} />
  const members = g.data?.members ?? []
  return (
    <Card>
      <CardHeader className="flex flex-row items-start justify-between space-y-0">
        <div>
          <CardTitle className="text-base">{g.data?.name}</CardTitle>
          {g.data?.description && <CardDescription>{g.data.description}</CardDescription>}
          {g.data?.rule && (
            <CardDescription>
              {ruleText(g.data.rule)}. {g.data.member_count?.toLocaleString()} card{g.data.member_count === 1 ? "" : "s"} match now
              {(g.data.member_count ?? 0) > members.length ? `; the first ${members.length} are listed` : ""}.
            </CardDescription>
          )}
        </div>
        {can("operate") && !g.data?.rule && (
          <Button size="sm" onClick={() => setAdding(true)}>
            <Plus className="mr-2 h-4 w-4" /> Add cards
          </Button>
        )}
      </CardHeader>
      <CardContent className="space-y-3">
        <ErrorBox error={remove.error} />
        {members.length === 0 ? (
          <Notice>No cards in this group.</Notice>
        ) : (
          <div className="rounded-md border">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>ICCID</TableHead>
                  <TableHead>MSISDN</TableHead>
                  <TableHead>Profile</TableHead>
                  <TableHead />
                </TableRow>
              </TableHeader>
              <TableBody>
                {members.map((c) => (
                  <TableRow key={c.id}>
                    <TableCell>
                      <Link href={`/cards/view/?id=${c.id}`} className="font-mono text-xs hover:underline">
                        {c.iccid}
                      </Link>
                    </TableCell>
                    <TableCell className="font-mono text-xs">{c.msisdn}</TableCell>
                    <TableCell className="text-sm">{c.profile_name}</TableCell>
                    <TableCell className="text-right">
                      {can("operate") && !g.data?.rule && (
                        <Button variant="ghost" size="sm" aria-label={`Remove ${c.iccid} from the group`} onClick={() => remove.mutate(c.id)}>
                          Remove
                        </Button>
                      )}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
      </CardContent>
      <Dialog open={adding} onOpenChange={setAdding}>
        <DialogContent className="max-h-[90vh] max-w-3xl overflow-y-auto">
          <DialogHeader>
            <DialogTitle>Add cards to {g.data?.name}</DialogTitle>
          </DialogHeader>
          <CardPicker selected={chosen} onChange={setChosen} />
          <ErrorBox error={add.error} />
          <DialogFooter>
            <Button variant="outline" onClick={() => setAdding(false)}>
              Cancel
            </Button>
            <Button disabled={chosen.size === 0 || add.isPending} onClick={() => add.mutate()}>
              Add {chosen.size} card{chosen.size === 1 ? "" : "s"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </Card>
  )
}

export default function GroupsPage() {
  const qc = useQueryClient()
  const { can } = useAuth()
  const [current, setCurrent] = useState<string | null>(null)
  const groups = useQuery({ queryKey: ["card-groups"], queryFn: cardGroupsAPI.list })
  const del = useMutation({
    mutationFn: (id: string) => cardGroupsAPI.delete(id),
    onSuccess: (_d, id) => {
      if (current === id) setCurrent(null)
      qc.invalidateQueries({ queryKey: ["card-groups"] })
    },
  })

  return (
    <div className="max-w-5xl space-y-6">
      <PageHeader back={<BackLink href="/cards/">Cards</BackLink>} title="Card groups" description="Named sets of cards, to target the same cards again." />
      {can("operate") && (
        <Card>
          <CardContent className="pt-6">
            <NewGroup />
          </CardContent>
        </Card>
      )}
      <ErrorBox error={groups.error ?? del.error} />
      <div className="rounded-md border">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Name</TableHead>
              <TableHead>Description</TableHead>
              <TableHead>Cards</TableHead>
              <TableHead />
            </TableRow>
          </TableHeader>
          <TableBody>
            {(groups.data?.data ?? []).map((g) => (
              <TableRow key={g.id} className={cn("cursor-pointer", current === g.id && "bg-muted")} onClick={() => setCurrent(g.id)}>
                <TableCell>
                  <button type="button" className="font-medium hover:underline" onClick={() => setCurrent(g.id)}>
                    {g.name}
                  </button>
                </TableCell>
                <TableCell className="text-sm text-muted-foreground">{g.description || "—"}</TableCell>
                <TableCell className="tabular-nums">
                  {g.member_count ?? "—"}
                  {g.rule && <span className="ml-2 text-xs text-muted-foreground">by rule</span>}
                </TableCell>
                <TableCell className="text-right">
                  {can("operate") && (
                    <Button
                      variant="ghost"
                      size="sm"
                      aria-label={`Delete group ${g.name}`}
                      onClick={(e) => {
                        e.stopPropagation()
                        if (window.confirm(`Delete the group "${g.name}"? The cards stay registered.`)) del.mutate(g.id)
                      }}
                    >
                      <Trash2 className="h-4 w-4" />
                    </Button>
                  )}
                </TableCell>
              </TableRow>
            ))}
            {groups.data && groups.data.data.length === 0 && (
              <TableRow>
                <TableCell colSpan={4} className="text-muted-foreground">
                  No groups yet.
                </TableCell>
              </TableRow>
            )}
          </TableBody>
        </Table>
      </div>
      {current && <Members key={current} groupId={current} />}
    </div>
  )
}
