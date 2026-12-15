import { Suspense } from "react";
import { TaskDetail } from "./TaskDetail";

// The detail view is fully client-rendered (live SSE); the boundary lets the
// static shell prerender while useParams resolves at request time.
export default function TaskDetailPage() {
  return (
    <Suspense fallback={<p className="text-sm text-zinc-500">読み込み中…</p>}>
      <TaskDetail />
    </Suspense>
  );
}
