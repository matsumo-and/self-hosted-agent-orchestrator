import type { TaskState } from "@/lib/api";

const styles: Record<TaskState, string> = {
  PENDING: "bg-zinc-200 text-zinc-800 dark:bg-zinc-700 dark:text-zinc-100",
  RESEARCHING: "bg-sky-100 text-sky-800 dark:bg-sky-900 dark:text-sky-100",
  IMPLEMENTING: "bg-blue-100 text-blue-800 dark:bg-blue-900 dark:text-blue-100",
  VERIFYING: "bg-indigo-100 text-indigo-800 dark:bg-indigo-900 dark:text-indigo-100",
  CREATING_PR: "bg-violet-100 text-violet-800 dark:bg-violet-900 dark:text-violet-100",
  WAITING_APPROVAL: "bg-amber-100 text-amber-900 dark:bg-amber-900 dark:text-amber-100",
  COMPLETED: "bg-emerald-100 text-emerald-800 dark:bg-emerald-900 dark:text-emerald-100",
  FAILED: "bg-red-100 text-red-800 dark:bg-red-900 dark:text-red-100",
  CANCELLED: "bg-zinc-100 text-zinc-500 dark:bg-zinc-800 dark:text-zinc-400",
};

export function StateBadge({ state }: { state: TaskState }) {
  return (
    <span
      className={`inline-block rounded px-2 py-0.5 font-mono text-xs font-medium whitespace-nowrap ${styles[state]}`}
    >
      {state}
    </span>
  );
}
