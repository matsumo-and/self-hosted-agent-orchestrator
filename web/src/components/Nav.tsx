"use client";

import Link from "next/link";
import { usePathname } from "next/navigation";
import { useEffect } from "react";
import { api, ApiError } from "@/lib/api";
import { useResource } from "@/lib/hooks";

interface SessionInfo {
  authenticated: boolean;
  method: "token" | "tailscale";
  user?: string;
}

const links = [
  { href: "/", label: "タスク" },
  { href: "/tasks/new", label: "新規" },
  { href: "/executions", label: "実行履歴" },
  { href: "/schedules", label: "定期実行" },
  { href: "/repositories", label: "リポジトリ" },
];

export function Nav() {
  const pathname = usePathname();
  const { data: session, error: sessionError } = useResource<SessionInfo>(pathname === "/login" ? null : "/session");
  const signedOut = sessionError instanceof ApiError && sessionError.status === 401;
  useEffect(() => {
    // api() does not redirect for /session itself; without a session nothing else works either.
    if (signedOut && pathname !== "/login") window.location.replace("/login");
  }, [signedOut, pathname]);
  if (pathname === "/login") return null;
  // Signed in through tailscale serve: identity comes from Tailscale, nothing to log out of.
  const viaTailscale = session?.method === "tailscale";

  async function logout() {
    await api("/session", { method: "DELETE" }).catch(() => {});
    // Full reload: routes kept alive by Next (Activity) would otherwise keep
    // task data and logs in memory and in the DOM after logout.
    window.location.replace("/login");
  }

  return (
    <header className="sticky top-0 z-10 border-b border-zinc-200 bg-white/90 backdrop-blur dark:border-zinc-800 dark:bg-zinc-950/90">
      <nav className="mx-auto flex max-w-4xl items-center gap-1 px-3 py-2 text-sm">
        <span className="mr-2 font-semibold">Orchestrator</span>
        {links.map((l) => {
          const active = l.href === "/" ? pathname === "/" : pathname.startsWith(l.href);
          return (
            <Link
              key={l.href}
              href={l.href}
              className={`rounded px-2 py-1.5 ${active ? "bg-zinc-200 dark:bg-zinc-800" : "hover:bg-zinc-100 dark:hover:bg-zinc-900"}`}
            >
              {l.label}
            </Link>
          );
        })}
        {!session && !sessionError ? null : viaTailscale ? (
          <span className="ml-auto truncate px-2 py-1.5 text-xs text-zinc-500" title="Tailscale で認証済み">
            {session?.user}
          </span>
        ) : (
          <button
            onClick={logout}
            className="ml-auto rounded px-2 py-1.5 text-zinc-500 hover:bg-zinc-100 dark:hover:bg-zinc-900"
          >
            ログアウト
          </button>
        )}
      </nav>
    </header>
  );
}
