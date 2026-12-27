package jobs

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// finalEventWaits is how many poll intervals Watch waits for the final state
// event of a job that is already final in the jobs table (the event is stored
// right after the state change) before it synthesizes the event.
const finalEventWaits = 3

// Watch sends the events of a job with seq > afterSeq in order and returns
// nil after the event of the final state was sent (or immediately, after the
// stored events, if the job was already final and nothing newer exists). The
// final state event carries the job result. Events stored by this instance are
// delivered immediately, those of other instances within WatchPollInterval.
func (e *Engine) Watch(ctx context.Context, id uuid.UUID, afterSeq int64, send func(Event) error) error {
	start, err := e.Get(ctx, id)
	if err != nil {
		return err
	}
	sig, unsub := e.hub.subscribe(id)
	defer unsub()
	t := time.NewTicker(e.cfg.WatchPollInterval.Duration)
	defer t.Stop()

	last := afterSeq
	misses := 0
	for first := true; ; first = false {
		r, err := e.flush(ctx, id, &last, send)
		if err != nil || r.sawFinal {
			return err
		}
		if r.rec != nil && State(r.rec.State).Final() {
			if first && r.sent == 0 && State(start.State).Final() {
				return nil // the caller has already seen everything
			}
			if misses++; misses > finalEventWaits {
				return send(Event{JobID: id, Seq: last, Time: time.Now(), Kind: EventState, State: State(r.rec.State),
					Message: r.rec.Error, Percent: -1, Result: json.RawMessage(r.rec.Result)})
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sig:
		case <-t.C:
		}
	}
}

type flushResult struct {
	rec      *Record
	sawFinal bool
	sent     int
}

// flush sends all stored events after *last.
func (e *Engine) flush(ctx context.Context, id uuid.UUID, last *int64, send func(Event) error) (flushResult, error) {
	var res flushResult
	rec, err := e.Get(ctx, id)
	if err != nil {
		return res, err
	}
	res.rec = &rec
	for {
		evs, err := e.Events(ctx, id, *last, 500)
		if err != nil {
			return res, err
		}
		for _, ev := range evs {
			if ev.Kind == EventState && ev.State.Final() {
				// The job may have finished after the state was read above.
				if !State(rec.State).Final() {
					if rec, err = e.Get(ctx, id); err != nil {
						return res, err
					}
					res.rec = &rec
				}
				res.sawFinal = true
				if ev.State == State(rec.State) && len(rec.Result) > 0 {
					ev.Result = json.RawMessage(rec.Result)
				}
			}
			if err := ctx.Err(); err != nil {
				return res, err
			}
			if err := send(ev); err != nil {
				return res, err
			}
			res.sent++
			*last = ev.Seq
		}
		if len(evs) < 500 {
			return res, nil
		}
	}
}
