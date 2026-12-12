// Embedded mode: the console shows a page without its own sidebar and top bar
// when another app frames it. Turned on by ?embedded=1
// (kept for the tab) or by the engine when the request carries X-Embedded: 1
// (it marks the HTML with data-embedded). ?embedded=0 turns it off.

const KEY = "ota.console.embedded"

export function isEmbedded(): boolean {
  if (typeof window === "undefined") return false
  const q = new URLSearchParams(window.location.search).get("embedded")
  if (q === "1" || q === "true") window.sessionStorage.setItem(KEY, "1")
  if (q === "0" || q === "false") window.sessionStorage.removeItem(KEY)
  return document.documentElement.dataset.embedded === "1" || window.sessionStorage.getItem(KEY) === "1"
}
