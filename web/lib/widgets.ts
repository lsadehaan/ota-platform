"use client"

// Loads /ui/widgets.js (the engine's custom elements) once and reports when
// the given element is defined.

import { useEffect, useState } from "react"
import { BASE } from "@/lib/base"

const WIDGETS = `${BASE}/ui/widgets.js`

export function useWidget(tag: string): boolean {
  const [ready, setReady] = useState(false)
  useEffect(() => {
    if (customElements.get(tag)) return setReady(true)
    if (!document.querySelector(`script[src="${WIDGETS}"]`)) {
      const el = document.createElement("script")
      el.type = "module"
      el.src = WIDGETS
      document.head.appendChild(el)
    }
    customElements.whenDefined(tag).then(() => setReady(true))
  }, [tag])
  return ready
}
