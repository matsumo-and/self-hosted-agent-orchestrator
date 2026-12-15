import type { Metadata, Viewport } from "next";
import { Suspense } from "react";
import { Nav } from "@/components/Nav";
import "./globals.css";

export const metadata: Metadata = {
  title: "Agent Orchestrator",
  description: "Self-hosted AI agent orchestrator",
  robots: { index: false, follow: false },
};

export const viewport: Viewport = {
  width: "device-width",
  initialScale: 1,
};

export default function RootLayout({ children }: LayoutProps<"/">) {
  return (
    <html lang="ja" className="h-full antialiased">
      <body className="flex min-h-full flex-col">
        <Suspense fallback={<div className="h-11 border-b border-zinc-200 dark:border-zinc-800" />}>
          <Nav />
        </Suspense>
        <main className="mx-auto w-full max-w-4xl flex-1 px-3 py-4">{children}</main>
      </body>
    </html>
  );
}
