"use client"

import React, { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { BackLink, DefinitionList, ErrorBox, PageHeader } from "@/components/common"
import { RequirePermission } from "@/components/require-permission"
import { fmt, locationsAPI } from "@/lib/globe"

function when(iso: string | null): string {
  return iso ? new Date(iso).toLocaleString() : "never"
}

function Upload({ which, title, description, columns }: { which: "switches" | "cells"; title: string; description: React.ReactNode; columns: string }) {
  const qc = useQueryClient()
  const [file, setFile] = useState<File | null>(null)
  const upload = useMutation({
    mutationFn: (f: File) => locationsAPI.upload(which, f),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["locations"] }),
  })
  return (
    <Card>
      <CardHeader>
        <CardTitle>{title}</CardTitle>
        <CardDescription>{description}</CardDescription>
      </CardHeader>
      <CardContent className="space-y-3">
        <p className="text-sm">
          Columns: <code className="text-xs">{columns}</code>
        </p>
        <input
          type="file"
          accept=".csv,text/csv"
          aria-label={`CSV file of ${which}`}
          onChange={(e) => {
            setFile(e.target.files?.[0] ?? null)
            upload.reset()
          }}
          className="block text-sm"
        />
        <Button disabled={!file || upload.isPending} onClick={() => file && upload.mutate(file)}>
          {upload.isPending ? "Importing" : "Replace the table"}
        </Button>
        <ErrorBox error={upload.error} />
        {upload.data && (
          <p className="text-sm text-muted-foreground">
            Imported {fmt.format(upload.data.rows)} rows. SIMs already on the globe are placed again.
          </p>
        )}
      </CardContent>
    </Card>
  )
}

function Locations() {
  const tables = useQuery({ queryKey: ["locations"], queryFn: locationsAPI.tables })
  const switches = useQuery({ queryKey: ["locations", "switches"], queryFn: locationsAPI.switches })
  return (
    <>
      <PageHeader
        back={<BackLink href="/globe/">Campaign globe</BackLink>}
        title="Location tables"
        description="The operator's tables that place SIMs on the campaign globe. Each upload replaces the whole table."
      />
      <div className="grid gap-6 lg:grid-cols-2">
        <Card>
          <CardHeader>
            <CardTitle>What is loaded</CardTitle>
          </CardHeader>
          <CardContent>
            <ErrorBox error={tables.error} />
            {tables.data && (
              <DefinitionList
                items={[
                  ["Switches", `${fmt.format(tables.data.switches)} in ${fmt.format(tables.data.regions)} regions`],
                  ["Switches loaded", when(tables.data.switches_imported_at)],
                  ["Radio cells", fmt.format(tables.data.cells)],
                  ["Radio cells loaded", when(tables.data.cells_imported_at)],
                ]}
              />
            )}
          </CardContent>
        </Card>
        <div />
        <Upload
          which="switches"
          title="Serving switches"
          description="Maps the global title of each MSC or VLR to a region and a point. The SMSC reports the serving switch with each delivery report; the longest matching prefix wins."
          columns="gt_prefix, name, region, lat, lon"
        />
        <Upload
          which="cells"
          title="Radio cells"
          description="Maps each radio cell to a point. Takes OpenCelliD exports as they are (radio, mcc, net, area, cell, lon, lat); a region column is optional."
          columns="mcc, mnc, area, cell, lat, lon, radio, region"
        />
      </div>
      {switches.data && switches.data.length > 0 && (
        <Card className="mt-6">
          <CardHeader>
            <CardTitle>Switches</CardTitle>
          </CardHeader>
          <CardContent>
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Global title prefix</TableHead>
                  <TableHead>Name</TableHead>
                  <TableHead>Region</TableHead>
                  <TableHead>Position</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {switches.data.map((s) => (
                  <TableRow key={s.gt_prefix}>
                    <TableCell className="font-mono text-xs">{s.gt_prefix}</TableCell>
                    <TableCell>{s.name}</TableCell>
                    <TableCell>{s.region}</TableCell>
                    <TableCell className="font-mono text-xs">
                      {s.lat.toFixed(4)} {s.lon.toFixed(4)}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </CardContent>
        </Card>
      )}
    </>
  )
}

export default function Page() {
  return (
    <RequirePermission need="admin">
      <Locations />
    </RequirePermission>
  )
}
