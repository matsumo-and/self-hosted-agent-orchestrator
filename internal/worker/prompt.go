package worker

import (
	"fmt"
	"strings"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/gitwt"
	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// BuildPrompt renders the instruction sent to the agent. It always starts with
// fixed text so user input can never be parsed as a CLI flag.
func BuildPrompt(t *task.Task, repo *task.Repository, wt *gitwt.Worktree) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are an autonomous software engineering agent run by an orchestrator.\n\n")
	fmt.Fprintf(&b, "Repository: %s\nWorking directory (a dedicated git worktree): %s\nBranch: %s (created from %s)\n\n", repo.Name, wt.Path, wt.Branch, wt.StartPoint)
	fmt.Fprintf(&b, "Rules:\n")
	fmt.Fprintf(&b, "- Work only inside the working directory above.\n")
	fmt.Fprintf(&b, "- Do not push, open pull requests, change git remotes or git config. The orchestrator handles that.\n")
	fmt.Fprintf(&b, "- Do not ask questions; nobody will answer. Make reasonable assumptions and state them.\n")
	fmt.Fprintf(&b, "- Run the project's tests or checks when practical.\n")
	fmt.Fprintf(&b, "- Finish with a short summary of what you changed and anything left undone.\n\n")
	fmt.Fprintf(&b, "Task title: %s\n\nTask instructions:\n%s\n", t.Title, t.Instruction)
	return b.String()
}
