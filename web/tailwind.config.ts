import type { Config } from "tailwindcss"

// Every colour, font and radius comes from the shared lab tokens
// (styles/lab-tokens.css). Colours that need an opacity modifier read the
// channel copies in app/globals.css (--ui-*).
const ch = (name: string) => `rgb(var(--ui-${name}) / <alpha-value>)`

const config: Config = {
  content: ["./app/**/*.{ts,tsx}", "./components/**/*.{ts,tsx}", "./lib/**/*.{ts,tsx}"],
  theme: {
    extend: {
      colors: {
        border: ch("line"),
        input: ch("line-2"),
        ring: ch("accent"),
        background: ch("bg"),
        foreground: ch("text"),
        primary: { DEFAULT: ch("accent"), foreground: ch("bg") },
        secondary: { DEFAULT: ch("well"), foreground: ch("text") },
        destructive: { DEFAULT: ch("crit"), foreground: ch("text") },
        muted: { DEFAULT: ch("well"), foreground: ch("text-2") },
        faint: ch("text-3"),
        accent: { DEFAULT: ch("select"), foreground: ch("accent") },
        card: { DEFAULT: ch("panel"), foreground: ch("text") },
        well: ch("well"),
        track: ch("track"),
        line2: ch("line-2"),
        info: ch("accent"),
        ok: { DEFAULT: ch("ok"), line: ch("ok-line") },
        warn: { DEFAULT: ch("warn"), bg: ch("warn-bg") },
        crit: { DEFAULT: ch("crit"), text: ch("crit-2"), bg: ch("crit-bg") },
      },
      fontFamily: {
        sans: ["var(--f-body)"],
        display: ["var(--f-display)"],
        mono: ["var(--f-mono)"],
      },
      borderRadius: {
        lg: "var(--r-card)",
        md: "var(--r-tile)",
        sm: "6px",
        panel: "var(--r-panel)",
      },
    },
  },
  plugins: [],
}
export default config
