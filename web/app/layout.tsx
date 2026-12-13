import "@fontsource-variable/sora"
import "@fontsource-variable/ibm-plex-sans"
import "@fontsource-variable/jetbrains-mono"
import "@/styles/lab-tokens.css"
import "./globals.css"
import type { Metadata } from "next"
import { AppShell } from "@/components/shell"

export const metadata: Metadata = {
  title: "OTA Platform",
}

export default function RootLayout({ children }: { children: React.ReactNode }) {
  return (
    <html lang="en">
      <body className="min-h-screen">
        <AppShell>{children}</AppShell>
      </body>
    </html>
  )
}
