import type { NextConfig } from "next";

const nextConfig: NextConfig = {
  // Proxy /api/* to the Go orchestrator so the UI works on its own port
  // (dev server, or the standalone server on this machine). Through tailscale
  // serve, /api is routed to Go directly and never reaches Next. The destination
  // is fixed at build time.
  async rewrites() {
    return [{ source: "/api/:path*", destination: `${process.env.ORCH_API_ORIGIN ?? "http://127.0.0.1:8080"}/api/:path*` }];
  },
  // Self-contained server (`node .next/standalone/server.js`) for the launchd job.
  output: "standalone",
  cacheComponents: true,
  partialPrefetching: true,
  reactCompiler: true,
  turbopack: {
    rules: {
      "*.css": {
        loaders: ["@tailwindcss/turbopack"],
        as: "*.css",
      },
    },
  },
};

export default nextConfig;
