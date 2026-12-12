"use client"

import React, { Suspense } from "react"
import "@fontsource-variable/sora"
import "@fontsource-variable/ibm-plex-sans"
import "@fontsource-variable/jetbrains-mono"
import "@/styles/lab-tokens.css"
import "@/components/globe/globe.css"
import { GlobePage } from "@/components/globe/globe-page"

export default function Page() {
  return (
    <Suspense fallback={null}>
      <GlobePage />
    </Suspense>
  )
}
