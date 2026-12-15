// Package events is an in-process pub/sub bus used to push state changes and
// log lines to SSE subscribers. Delivery is best effort: slow subscribers drop
// events, and clients recover the gap from the database (Last-Event-ID).
package events

import (
	"sync"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/task"
)

// TaskChanged is published after a task row is committed with a new state or fields.
type TaskChanged struct {
	Task *task.Task
	From task.State // empty when the state did not change
}

// LogEntry is a normalized line of execution output, already persisted.
type LogEntry struct {
	ID          int64     `json:"id"`
	TaskID      string    `json:"task_id"`
	ExecutionID string    `json:"execution_id"`
	TS          time.Time `json:"ts"`
	Stream      string    `json:"stream"`
	Kind        string    `json:"kind"`
	Content     string    `json:"content"`
}

// Event is either *TaskChanged or *LogEntry.
type Event interface{ taskID() string }

func (e *TaskChanged) taskID() string { return e.Task.ID }
func (e *LogEntry) taskID() string    { return e.TaskID }

// TaskID returns the id of the task an event belongs to.
func TaskID(e Event) string { return e.taskID() }

// Bus fans out events to subscribers.
type Bus struct {
	mu   sync.Mutex
	subs map[*subscription]struct{}
}

type subscription struct {
	taskID string // empty = all tasks
	ch     chan Event
}

// NewBus returns an empty bus.
func NewBus() *Bus { return &Bus{subs: map[*subscription]struct{}{}} }

// Subscribe registers a subscriber. taskID filters to one task; empty receives all.
// The returned cancel func must be called to release resources.
func (b *Bus) Subscribe(taskID string, buffer int) (<-chan Event, func()) {
	s := &subscription{taskID: taskID, ch: make(chan Event, buffer)}
	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	var once sync.Once
	return s.ch, func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, s)
			b.mu.Unlock()
			close(s.ch)
		})
	}
}

// Publish delivers e to matching subscribers without blocking.
func (b *Bus) Publish(e Event) {
	if b == nil {
		return
	}
	id := e.taskID()
	b.mu.Lock()
	defer b.mu.Unlock()
	for s := range b.subs {
		if s.taskID != "" && s.taskID != id {
			continue
		}
		select {
		case s.ch <- e:
		default: // drop; subscriber will resync from the DB
		}
	}
}
