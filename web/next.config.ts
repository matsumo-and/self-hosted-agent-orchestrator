import type { NextConfig } from "next";

const nextConfig: NextConfig = {
  // Dev only: proxy /api/* to the Go orchestrator. In production, tailscale serve
  // routes /api/* directly to Go, so the browser talks to it on the same origin.
  async rewrites() {
    return process.env.NODE_ENV === "development"
      ? [{ source: "/api/:path*", destination: `${process.env.ORCH_API_ORIGIN ?? "http://127.0.0.1:8080"}/api/:path*` }]
      : [];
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
