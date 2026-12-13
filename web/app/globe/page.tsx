"use client"

import React, { Suspense } from "react"
import "@/components/globe/globe.css"
import { GlobePage } from "@/components/globe/globe-page"

export default function Page() {
  return (
    <Suspense fallback={null}>
      <GlobePage />
    </Suspense>
  )
}
