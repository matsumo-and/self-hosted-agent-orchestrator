"use client";

import { useEffect, useRef, useState } from "react";
import type { LogEntry } from "@/lib/api";

const kindStyle: Record<LogEntry["kind"], string> = {
  system: "text-zinc-500",
  text: "text-zinc-900 dark:text-zinc-100",
  tool_use: "text-blue-700 dark:text-blue-300",
  tool_result: "text-zinc-600 dark:text-zinc-400",
  result: "text-emerald-700 dark:text-emerald-300 font-semibold",
  raw: "text-zinc-500",
  setup: "text-violet-700 dark:text-violet-300",
  verify: "text-amber-700 dark:text-amber-300",
  git: "text-teal-700 dark:text-teal-300",
  gh: "text-teal-700 dark:text-teal-300",
};

const kindLabel: Record<LogEntry["kind"], string> = {
  system: "sys",
  text: "msg",
  tool_use: "tool",
  tool_result: "out",
  result: "end",
  raw: "raw",
  setup: "set",
  verify: "chk",
  git: "git",
  gh: "gh",
};

export function LogView({ logs }: { logs: LogEntry[] }) {
  const box = useRef<HTMLDivElement>(null);
  const [follow, setFollow] = useState(true);

  useEffect(() => {
    if (follow && box.current) box.current.scrollTop = box.current.scrollHeight;
  }, [logs, follow]);

  function onScroll() {
    const el = box.current;
    if (!el) return;
    setFollow(el.scrollHeight - el.scrollTop - el.clientHeight < 40);
  }

  return (
    <div className="relative">
      <div
        ref={box}
        onScroll={onScroll}
        className="h-[60vh] overflow-y-auto rounded border border-zinc-200 bg-zinc-50 p-2 font-mono text-xs leading-relaxed dark:border-zinc-800 dark:bg-zinc-950"
      >
        {logs.length === 0 && <p className="text-zinc-500">ログはまだありません。</p>}
        {logs.map((l) => (
          <div key={l.id} className={`flex gap-2 ${l.stream === "stderr" ? "text-red-600" : kindStyle[l.kind]}`}>
            <span className="w-8 shrink-0 text-right text-zinc-400 select-none">{kindLabel[l.kind]}</span>
            <span className="min-w-0 flex-1 break-words whitespace-pre-wrap">{l.content}</span>
          </div>
        ))}
      </div>
      {!follow && (
        <button
          className="btn-secondary absolute right-3 bottom-3 bg-white py-1 dark:bg-zinc-900"
          onClick={() => setFollow(true)}
        >
          最新へ
        </button>
      )}
    </div>
  );
}
