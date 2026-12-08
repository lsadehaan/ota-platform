/** @type {import('next').NextConfig} */
// Static export: the engine serves out/ at / on the same origin as /api/v1.
const nextConfig = {
  output: 'export',
  trailingSlash: true,
  images: { unoptimized: true },
  poweredByHeader: false,
}
module.exports = nextConfig
