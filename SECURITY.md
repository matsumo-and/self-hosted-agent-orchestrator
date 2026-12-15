# Security Policy

This is a personal, self-hosted project intended to run only inside a private Tailscale network.

## Reporting a vulnerability

Please do **not** open a public issue. Use GitHub's private vulnerability reporting
("Security" tab → "Report a vulnerability") for this repository.

## Design notes

- Servers bind to `127.0.0.1` only; remote access is via `tailscale serve` (no Funnel).
- Agent and GitHub credentials are never stored in the database or written to logs.
- Agents cannot push, create PRs or merge; those steps are performed (or withheld) by the orchestrator.
