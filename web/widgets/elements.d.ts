// The custom elements in JSX of the console pages.
import type { DetailedHTMLProps, HTMLAttributes } from "react"

declare global {
  namespace JSX {
    interface IntrinsicElements {
      "idnteq-campaign-globe": DetailedHTMLProps<HTMLAttributes<HTMLElement>, HTMLElement> & {
        campaign?: string
        simulation?: string
        "api-base"?: string
        "sim-link"?: string
      }
    }
  }
}
