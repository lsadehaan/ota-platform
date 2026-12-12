// Builds /ui/widgets.js (and the detailed coastline beside it) into public/,
// so the static export serves them from the engine.
import { build } from "esbuild"
import { copyFileSync, mkdirSync } from "node:fs"
import { dirname, join } from "node:path"
import { fileURLToPath } from "node:url"

const web = join(dirname(fileURLToPath(import.meta.url)), "..")
const out = join(web, "public", "ui")
mkdirSync(out, { recursive: true })
await build({
  entryPoints: [join(web, "widgets", "index.ts")],
  outfile: join(out, "widgets.js"),
  bundle: true,
  format: "esm",
  target: "es2020",
  minify: true,
  sourcemap: false,
  legalComments: "eof",
  logLevel: "warning",
})
copyFileSync(join(web, "node_modules", "world-atlas", "land-50m.json"), join(out, "land-50m.json"))
