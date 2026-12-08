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
import { BackLink, ErrorBox, FieldError, Loading, Notice, PageHeader } from "@/components/common"
import { CardPicker } from "@/components/card-picker"
import { cardGroupsAPI } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { cn } from "@/lib/utils"
import type { Card as SimCard } from "@/lib/types"

function NewGroup() {
  const qc = useQueryClient()
  const [name, setName] = useState("")
  const [description, setDescription] = useState("")
  const [tried, setTried] = useState(false)
  const create = useMutation({
    mutationFn: () => cardGroupsAPI.create({ name: name.trim(), description: description.trim() || undefined }),
    onSuccess: () => {
      setName("")
      setDescription("")
      setTried(false)
      qc.invalidateQueries({ queryKey: ["card-groups"] })
    },
  })
  return (
    <form
      className="flex flex-wrap items-start gap-3"
      onSubmit={(e) => {
        e.preventDefault()
        setTried(true)
        if (name.trim()) create.mutate()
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
      <Button type="submit" className="mt-7" disabled={create.isPending}>
        <Plus className="mr-2 h-4 w-4" /> Create group
      </Button>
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
        </div>
        {can("operate") && (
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
                      {can("operate") && (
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
                <TableCell className="tabular-nums">{g.member_count ?? "—"}</TableCell>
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
