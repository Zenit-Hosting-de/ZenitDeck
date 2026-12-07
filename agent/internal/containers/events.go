package containers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
)

// EventEmitter receives one agent event (kind, message, attributes).
type EventEmitter func(kind, message string, attrs map[string]string)

// engineEvent is one object of the engine's /events stream.
type engineEvent struct {
	Type   string `json:"Type"`
	Action string `json:"Action"`
	Actor  struct {
		ID         string            `json:"ID"`
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`
}

// maxEventBytes bounds one decoded engine event.
const maxEventBytes = 1 << 20

// WatchEvents follows the engine's container events and reports the
// configured actions (Config.Events) as agent events "container_<action>"
// until ctx is canceled. Connection errors (no engine installed, daemon
// restarts) are retried after events.retry_seconds; nothing is reported
// for them, so hosts without a container runtime stay quiet.
func (s *Service) WatchEvents(ctx context.Context, emit EventEmitter) {
	if s.cfg.Events.Disabled || len(s.cfg.Events.Actions) == 0 {
		return
	}
	retry := time.Duration(s.cfg.Events.RetrySeconds) * time.Second
	lim := &eventLimiter{max: s.cfg.Events.MaxPerMinute, now: time.Now}
	for {
		err := s.watchOnce(ctx, emit, lim)
		if ctx.Err() != nil {
			return
		}
		s.log.Debug("container event watcher reconnects", "err", err, "retry", retry)
		t := time.NewTimer(retry)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (s *Service) watchOnce(ctx context.Context, emit EventEmitter, lim *eventLimiter) error {
	filters, err := json.Marshal(map[string][]string{"type": {"container"}, "event": s.cfg.Events.Actions})
	if err != nil {
		return err
	}
	body, _, err := s.engine.stream(ctx, "GET", "/events", url.Values{"filters": {string(filters)}})
	if err != nil {
		return err
	}
	defer body.Close()
	dec := json.NewDecoder(&limitedLineReader{r: body, max: maxEventBytes})
	for {
		var ev engineEvent
		if err := dec.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("engine closed the event stream")
			}
			return err
		}
		if ev.Type != "container" || ev.Action == "" {
			continue
		}
		// Podman and older engines append details ("exec_start: sh").
		action, _, _ := strings.Cut(ev.Action, ":")
		if !containsString(s.cfg.Events.Actions, action) {
			continue
		}
		dropped, ok := lim.allow()
		if !ok {
			continue
		}
		if dropped > 0 {
			emit("container_events_dropped", fmt.Sprintf("%d container events dropped (events.max_per_minute)", dropped),
				map[string]string{"dropped": fmt.Sprint(dropped)})
		}
		kind, msg, attrs := eventToAgent(action, ev)
		emit(kind, msg, attrs)
	}
}

// eventToAgent maps an engine event to an agent event.
func eventToAgent(action string, ev engineEvent) (kind, message string, attrs map[string]string) {
	a := ev.Actor.Attributes
	name := strings.TrimPrefix(a["name"], "/")
	attrs = map[string]string{
		"container_id":   truncate(ev.Actor.ID, 64),
		"container_name": truncate(name, 128),
	}
	if img := a["image"]; img != "" {
		attrs["image"] = truncate(img, 256)
	}
	if p := a["com.docker.compose.project"]; p != "" {
		attrs["compose_project"] = truncate(p, 128)
	}
	msg := fmt.Sprintf("container %s: %s", name, action)
	if code, ok := a["exitCode"]; ok && action == "die" {
		attrs["exit_code"] = truncate(code, 16)
		msg = fmt.Sprintf("container %s exited with code %s", name, code)
	}
	return "container_" + action, msg, attrs
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// eventLimiter allows max events per minute. allow reports how many events
// were dropped since the last allowed one.
type eventLimiter struct {
	max     int
	now     func() time.Time
	window  time.Time
	count   int
	dropped int
}

func (l *eventLimiter) allow() (dropped int, ok bool) {
	now := l.now()
	if now.Sub(l.window) >= time.Minute {
		l.window, l.count = now, 0
	}
	if l.count >= l.max {
		l.dropped++
		return 0, false
	}
	l.count++
	dropped, l.dropped = l.dropped, 0
	return dropped, true
}

// limitedLineReader fails when one JSON object (newline-delimited) grows
// beyond max bytes, so a misbehaving engine cannot exhaust memory.
type limitedLineReader struct {
	r    io.Reader
	max  int
	line int
}

func (l *limitedLineReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	for _, b := range p[:n] {
		if b == '\n' {
			l.line = 0
			continue
		}
		l.line++
		if l.line > l.max {
			return 0, errors.New("engine event exceeds the size limit")
		}
	}
	return n, err
}
