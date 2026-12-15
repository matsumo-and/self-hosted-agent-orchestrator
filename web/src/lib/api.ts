// Thin client for the Go orchestrator API. The browser talks to /api on the
// same origin (proxied to Go in dev, routed by tailscale serve in production).

export type TaskState =
  | "PENDING"
  | "RESEARCHING"
  | "IMPLEMENTING"
  | "VERIFYING"
  | "CREATING_PR"
  | "WAITING_APPROVAL"
  | "COMPLETED"
  | "FAILED"
  | "CANCELLED";

export const ALL_STATES: TaskState[] = [
  "PENDING",
  "RESEARCHING",
  "IMPLEMENTING",
  "VERIFYING",
  "CREATING_PR",
  "WAITING_APPROVAL",
  "COMPLETED",
  "FAILED",
  "CANCELLED",
];

export const ACTIVE_STATES: TaskState[] = ["RESEARCHING", "IMPLEMENTING", "VERIFYING", "CREATING_PR"];

export const isActive = (s: TaskState) => ACTIVE_STATES.includes(s);
export const canCancel = (s: TaskState) => s === "PENDING" || s === "WAITING_APPROVAL" || isActive(s);
export const canRetry = (s: TaskState) => s === "FAILED" || s === "CANCELLED";
export const isTerminal = (s: TaskState) => s === "COMPLETED" || s === "FAILED" || s === "CANCELLED";

/** Only https links are rendered as links (the URL comes from gh output). */
export const isHttpsUrl = (u: string) => {
  try {
    return new URL(u).protocol === "https:";
  } catch {
    return false;
  }
};

export interface Task {
  id: string;
  title: string;
  instruction: string;
  repository_id: string;
  runtime: string;
  /** What created the task: ui, schedule, github_issue. */
  source: string;
  /** e.g. "github.com/o/r#12" for an issue. */
  source_ref: string;
  state: TaskState;
  priority: number;
  base_branch: string;
  branch: string;
  worktree_path: string;
  pr_url: string;
  commit_sha: string;
  worktree_removed_at: string | null;
  attempt: number;
  version: number;
  research: boolean;
  plan: string;
  logs_purged_at: string | null;
  iteration: number;
  limits: { max_iterations: number; timeout_sec: number; budget_usd: number };
  cost_usd: number;
  error: { code: string; message: string } | null;
  cancel_requested: boolean;
  created_at: string;
  started_at: string | null;
  finished_at: string | null;
  updated_at: string;
}

export interface Repository {
  id: string;
  name: string;
  local_path: string;
  default_branch: string;
  remote_url: string;
  setup_command: string;
  verify_command: string;
  create_pr: boolean;
  /** Concurrent tasks allowed for this repository; 0 = no limit. */
  max_concurrent: number;
  /** Hold finished work in WAITING_APPROVAL until approved. */
  require_approval: boolean;
  /** Open issues with this label (opened by collaborators) become tasks; "" = off. */
  issue_label: string;
}

export interface Schedule {
  id: string;
  repository_id: string;
  title: string;
  instruction: string;
  /** 5-field cron in the Mac's local time. */
  cron: string;
  enabled: boolean;
  research: boolean;
  timeout_sec: number;
  budget_usd: number;
  max_iterations: number;
  next_run_at: string | null;
  last_run_at: string | null;
  last_task_id: string;
}

export interface LogEntry {
  id: number;
  task_id: string;
  execution_id: string;
  ts: string;
  stream: "stdout" | "stderr";
  kind: "system" | "text" | "tool_use" | "tool_result" | "result" | "raw" | "setup" | "verify" | "git" | "gh";
  content: string;
}

export interface Execution {
  id: string;
  task_id: string;
  attempt: number;
  iteration: number;
  phase: string;
  kind: string;
  status: string;
  command: string;
  exit_code?: number;
  cost_usd?: number;
  error_message?: string;
  started_at: string;
  finished_at?: string;
}

export interface ExecutionSummary extends Execution {
  task_title: string;
  task_state: TaskState;
}

export const EXEC_STATUSES = ["running", "succeeded", "failed", "killed", "orphaned"] as const;

export interface SystemInfo {
  version: string;
  runtimes: string[];
  default_runtime: string;
  workers: { running: number; max: number; limit: number };
  defaults: { timeout_sec: number; budget_usd: number; max_iterations: number; research: boolean };
}

export class ApiError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
  ) {
    super(message);
  }
}

export async function api<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(`/api${path}`, {
    ...init,
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", ...init?.headers },
  });
  if (res.status === 401 && typeof window !== "undefined" && !path.startsWith("/session")) {
    window.location.assign("/login"); // eslint-disable-line @next/next/no-location-assign-relative-destination -- full reload clears client state after logout/expiry
  }
  if (res.status === 204) return undefined as T;
  const body = await res.json().catch(() => null);
  if (!res.ok) {
    const code = body?.error?.code ?? "error";
    let message = body?.error?.message ?? res.statusText;
    if (res.status === 403 && code === "forbidden" && message === "origin not allowed" && typeof window !== "undefined") {
      message = `このアドレス（${window.location.origin}）からの操作は許可されていません。tailscale serve の URL か localhost から開くか、ORCH_ALLOWED_ORIGINS にこのオリジンを追加してください。`;
    }
    throw new ApiError(res.status, code, message);
  }
  return body as T;
}

export const post = <T>(path: string, data?: unknown) =>
  api<T>(path, { method: "POST", body: data === undefined ? undefined : JSON.stringify(data) });

export const patch = <T>(path: string, data: unknown) => api<T>(path, { method: "PATCH", body: JSON.stringify(data) });
export const put = <T>(path: string, data: unknown) => api<T>(path, { method: "PUT", body: JSON.stringify(data) });

/** Returns whichever task snapshot is newer; ties prefer the incoming one. */
export function newerTask(prev: Task | null, next: Task): Task {
  return prev && prev.id === next.id && prev.version > next.version ? prev : next;
}
