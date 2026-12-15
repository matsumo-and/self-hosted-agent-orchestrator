package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/matsumo-and/self-hosted-agent-orchestrator/internal/events"
)

const ssePing = 15 * time.Second

type sseWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func startSSE(w http.ResponseWriter) *sseWriter {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	s := &sseWriter{w: w, rc: http.NewResponseController(w)}
	_ = s.rc.Flush()
	return s
}

func (s *sseWriter) send(event, id string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if id != "" {
		if _, err := fmt.Fprintf(s.w, "id: %s\n", id); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, b); err != nil {
		return err
	}
	return s.rc.Flush()
}

func (s *sseWriter) ping() error {
	if _, err := fmt.Fprint(s.w, ": ping\n\n"); err != nil {
		return err
	}
	return s.rc.Flush()
}

// taskStream streams a task's state and logs. The event bus is only used as a
// wake-up signal; log lines are always read from the database after the last
// delivered id, so a slow client or a dropped notification never loses lines,
// and reconnects resume via Last-Event-ID.
func (s *Server) taskStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx := r.Context()
	// Subscribe before reading the DB so nothing committed in between is missed.
	ch, unsubscribe := s.opts.Bus.Subscribe(id, 64)
	defer unsubscribe()

	t, err := s.store.GetTask(ctx, id)
	if err != nil {
		s.storeError(w, err)
		return
	}
	var lastID int64
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		lastID, _ = strconv.ParseInt(v, 10, 64)
	} else if v := r.URL.Query().Get("after_id"); v != "" {
		lastID, _ = strconv.ParseInt(v, 10, 64)
	}

	sse := startSSE(w)
	if sse.send("state", "", toTaskDTO(t)) != nil {
		return
	}
	lastVersion := t.Version
	// refreshState re-reads the task and sends it if it changed. Bus
	// notifications can be dropped or reordered under load, so the DB, not the
	// event payload, is the source of truth.
	refreshState := func() bool {
		cur, err := s.store.GetTask(ctx, id)
		if err != nil {
			return false
		}
		if cur.Version <= lastVersion {
			return true
		}
		lastVersion = cur.Version
		return sse.send("state", "", toTaskDTO(cur)) == nil
	}
	flushLogs := func() bool {
		for {
			logs, err := s.store.ListLogs(ctx, id, lastID, 500)
			if err != nil {
				return false
			}
			for _, l := range logs {
				if sse.send("log", strconv.FormatInt(l.ID, 10), l) != nil {
					return false
				}
				lastID = l.ID
			}
			if len(logs) < 500 {
				return true
			}
		}
	}
	if !flushLogs() {
		return
	}

	ping := time.NewTicker(ssePing)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ping.C:
			// Also a safety net for dropped notifications.
			if sse.ping() != nil || !flushLogs() || !refreshState() {
				return
			}
		case _, ok := <-ch:
			if !ok {
				return
			}
			// Coalesce whatever else is queued; one DB read covers all of it.
		drain:
			for {
				select {
				case _, ok := <-ch:
					if !ok {
						return
					}
				default:
					break drain
				}
			}
			if !flushLogs() || !refreshState() {
				return
			}
		}
	}
}

// globalStream pushes task changes for list views. Notifications may be dropped
// under load; clients refetch the list on (re)connect and periodically.
func (s *Server) globalStream(w http.ResponseWriter, r *http.Request) {
	ch, unsubscribe := s.opts.Bus.Subscribe("", 256)
	defer unsubscribe()
	sse := startSSE(w)
	ping := time.NewTicker(ssePing)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if sse.ping() != nil {
				return
			}
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if tc, isTask := ev.(*events.TaskChanged); isTask {
				if sse.send("task", "", toTaskDTO(tc.Task)) != nil {
					return
				}
			}
		}
	}
}
