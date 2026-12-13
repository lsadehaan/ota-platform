/** @type {import('next').NextConfig} */
// Static export: the engine serves out/ at / on the same origin as /api/v1.
// A production build uses the base path /__ota_base__, which the engine replaces in
// every file it serves with the prefix the request came through (nothing when the
// console is opened directly, /p/<instance> behind the IDNTEQ console's proxy).
const nextConfig = {
  output: "export",
  trailingSlash: true,
  images: { unoptimized: true },
  poweredByHeader: false,
  basePath: process.env.NODE_ENV === "production" ? "/__ota_base__" : "",
}
module.exports = nextConfig
