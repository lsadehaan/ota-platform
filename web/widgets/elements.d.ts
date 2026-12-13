// The custom elements in JSX of the web app's pages.
import type { DetailedHTMLProps, HTMLAttributes } from "react"

type OTAWidget = DetailedHTMLProps<HTMLAttributes<HTMLElement>, HTMLElement> & {
  campaign?: string
  simulation?: string
  base?: string
  instance?: string
}

declare module "react" {
  namespace JSX {
    interface IntrinsicElements {
      "idnteq-ota-campaign-globe": OTAWidget & { "sim-link"?: string; "cell-px"?: string; "no-summary"?: boolean }
      "idnteq-ota-campaign-overview": OTAWidget & { "campaign-link"?: string }
    }
  }
}
