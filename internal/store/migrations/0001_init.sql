CREATE TABLE repositories (
  id              TEXT PRIMARY KEY,
  name            TEXT NOT NULL UNIQUE,
  local_path      TEXT NOT NULL UNIQUE,
  default_branch  TEXT NOT NULL DEFAULT 'main',
  remote_url      TEXT NOT NULL DEFAULT '',
  setup_command   TEXT NOT NULL DEFAULT '',
  verify_command  TEXT NOT NULL DEFAULT '',
  created_at      TEXT NOT NULL,
  updated_at      TEXT NOT NULL
);

CREATE TABLE tasks (
  id               TEXT PRIMARY KEY,
  title            TEXT NOT NULL,
  instruction      TEXT NOT NULL,
  repository_id    TEXT NOT NULL REFERENCES repositories(id),
  runtime          TEXT NOT NULL,
  state            TEXT NOT NULL,
  priority         INTEGER NOT NULL DEFAULT 0,
  source           TEXT NOT NULL DEFAULT 'ui',
  base_branch      TEXT NOT NULL,
  branch           TEXT NOT NULL DEFAULT '',
  worktree_path    TEXT NOT NULL DEFAULT '',
  pr_url           TEXT NOT NULL DEFAULT '',
  attempt          INTEGER NOT NULL DEFAULT 1,
  iteration        INTEGER NOT NULL DEFAULT 0,
  max_iterations   INTEGER NOT NULL,
  timeout_sec      INTEGER NOT NULL,
  budget_usd       REAL    NOT NULL,
  cost_usd         REAL    NOT NULL DEFAULT 0,
  agent_session_id TEXT NOT NULL DEFAULT '',
  error_code       TEXT NOT NULL DEFAULT '',
  error_message    TEXT NOT NULL DEFAULT '',
  cancel_requested INTEGER NOT NULL DEFAULT 0,
  version          INTEGER NOT NULL DEFAULT 0,
  created_at       TEXT NOT NULL,
  started_at       TEXT,
  finished_at      TEXT,
  updated_at       TEXT NOT NULL
);
CREATE INDEX idx_tasks_state_priority ON tasks(state, priority DESC, created_at);
CREATE INDEX idx_tasks_created ON tasks(created_at DESC, id DESC);

CREATE TABLE executions (
  id               TEXT PRIMARY KEY,
  task_id          TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  attempt          INTEGER NOT NULL,
  iteration        INTEGER NOT NULL,
  phase            TEXT NOT NULL,
  kind             TEXT NOT NULL,
  status           TEXT NOT NULL,
  command          TEXT NOT NULL,
  pid              INTEGER,
  pgid             INTEGER,
  proc_started_at  TEXT NOT NULL DEFAULT '',
  log_path         TEXT NOT NULL DEFAULT '',
  exit_code        INTEGER,
  cost_usd         REAL,
  agent_session_id TEXT NOT NULL DEFAULT '',
  error_message    TEXT NOT NULL DEFAULT '',
  started_at       TEXT NOT NULL,
  finished_at      TEXT
);
CREATE INDEX idx_exec_task ON executions(task_id, started_at);
CREATE INDEX idx_exec_running ON executions(status) WHERE status = 'running';

CREATE TABLE log_entries (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id       TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  execution_id  TEXT NOT NULL REFERENCES executions(id) ON DELETE CASCADE,
  ts            TEXT NOT NULL,
  stream        TEXT NOT NULL,
  kind          TEXT NOT NULL,
  content       TEXT NOT NULL
);
CREATE INDEX idx_log_task ON log_entries(task_id, id);

CREATE TABLE task_events (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id     TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  ts          TEXT NOT NULL,
  type        TEXT NOT NULL,
  from_state  TEXT NOT NULL DEFAULT '',
  to_state    TEXT NOT NULL DEFAULT '',
  actor       TEXT NOT NULL,
  message     TEXT NOT NULL DEFAULT '',
  data        TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX idx_events_task ON task_events(task_id, id);

CREATE TABLE settings (
  key         TEXT PRIMARY KEY,
  value       TEXT NOT NULL,
  updated_at  TEXT NOT NULL
);
