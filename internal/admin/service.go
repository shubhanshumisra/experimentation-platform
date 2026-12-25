// Package admin is the control plane: every change to an experiment goes
// through Do, which reads the latest config from the shared store, applies
// one lifecycle action, saves the result as a new config version together
// with who made the change and why, and announces the version on pub/sub.
// Serving instances never write; they only read the store when told to.
package admin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
)

// Errors that the API maps to status codes.
var (
	ErrNotFound       = errors.New("experiment not found")
	ErrExists         = errors.New("experiment already exists")
	ErrReasonRequired = errors.New("a reason is required for every change")
	ErrKeyReused      = errors.New("idempotency key was already used for a different change")
	ErrBusy           = errors.New("too many concurrent changes; retry")
)

// RevisionError: the action was made against an old revision of the
// experiment, so someone else changed it in between. Nothing is applied.
type RevisionError struct {
	Experiment string
	Got, Have  int64
}

func (e *RevisionError) Error() string {
	return fmt.Sprintf("experiment %q is at revision %d, not %d: reload it and try again", e.Experiment, e.Have, e.Got)
}

// Command is one admin request.
type Command struct {
	Experiment string
	Action     assign.Action
	Input      assign.Input
	// Revision is the experiment revision the caller saw. Required for every
	// action except register.
	Revision       int64
	Actor          string
	Reason         string
	IdempotencyKey string
}

// Outcome is the result of a command.
type Outcome struct {
	Experiment    assign.Experiment `json:"experiment"`
	ConfigVersion int64             `json:"configVersion"`
	Change        assign.Change     `json:"change"`
	// Replayed is true when this is the stored result of an earlier request
	// with the same idempotency key (a double click), not a new change.
	Replayed bool `json:"replayed"`
	// Announced is false when the version was saved but the pub/sub message
	// failed: servers still pick it up at their next poll.
	Announced bool     `json:"announced"`
	Warnings  []string `json:"warnings,omitempty"`
}

// Service runs commands. Store is shared by every instance (Mongo in
// production); Publisher announces new versions.
type Service struct {
	Store     assign.ChangeStore
	Publisher *assign.Publisher
	Now       func() time.Time
	Log       *slog.Logger
}

// attempts bounds retries when another change (to any experiment) took the
// next config version first.
const attempts = 8

// Do runs one command.
func (s *Service) Do(ctx context.Context, cmd Command) (*Outcome, error) {
	cmd.Reason = strings.TrimSpace(cmd.Reason)
	if cmd.Reason == "" {
		return nil, ErrReasonRequired
	}
	if cmd.Action == assign.ActRegister {
		if cmd.Input.Spec == nil {
			return nil, fmt.Errorf("%w: spec is required", assign.ErrInvalid)
		}
		cmd.Experiment = cmd.Input.Spec.Key
	}
	if out, err := s.replay(ctx, cmd); out != nil || err != nil {
		return out, err
	}
	for i := 0; i < attempts; i++ {
		cfg, err := s.Store.Fetch(ctx)
		if err != nil {
			return nil, err
		}
		next := cfg.Clone()
		next.Version = cfg.Version + 1
		idx := next.Find(cmd.Experiment)
		var before *assign.Experiment
		var after assign.Experiment
		if cmd.Action == assign.ActRegister {
			if idx >= 0 {
				return nil, ErrExists
			}
			if after, err = assign.Apply(assign.Experiment{}, cmd.Action, cmd.Input); err != nil {
				return nil, err
			}
			next.Experiments = append(next.Experiments, after)
		} else {
			if idx < 0 {
				return nil, ErrNotFound
			}
			cur := next.Experiments[idx]
			if cmd.Revision != cur.Revision {
				return nil, &RevisionError{Experiment: cmd.Experiment, Got: cmd.Revision, Have: cur.Revision}
			}
			if after, err = assign.Apply(cur, cmd.Action, cmd.Input); err != nil {
				return nil, err
			}
			b := cur.Clone()
			before = &b
			next.Experiments[idx] = after
		}
		if err := next.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %v", assign.ErrInvalid, err)
		}
		a := after.Clone()
		ch := assign.Change{
			Experiment: cmd.Experiment, Action: cmd.Action, Actor: cmd.Actor, Reason: cmd.Reason,
			IdempotencyKey: cmd.IdempotencyKey, At: s.now(), Before: before, After: &a,
		}
		stored, err := s.Store.SaveChange(ctx, next, ch)
		if errors.Is(err, assign.ErrVersionConflict) {
			// Either another change took this version (read again and
			// re-apply on top of it; a change to the same experiment then
			// fails the revision check) or a concurrent duplicate request
			// saved first (replay its result).
			if out, rerr := s.replay(ctx, cmd); out != nil || rerr != nil {
				return out, rerr
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		ch.Version = stored.Version
		out := &Outcome{Experiment: after, ConfigVersion: stored.Version, Change: ch, Announced: true}
		if cmd.Action == assign.ActReshuffle {
			out.Warnings = append(out.Warnings, "every unit was dealt to an arm again: do not combine results from before and after this version")
		}
		if err := s.Publisher.Announce(ctx, stored.Version); err != nil {
			out.Announced = false
			out.Warnings = append(out.Warnings, "saved, but the pub/sub announcement failed: servers pick the change up at their next poll")
			s.log().Warn("change saved but not announced", "version", stored.Version, "err", err)
		}
		s.log().Info("experiment changed", "experiment", cmd.Experiment, "action", cmd.Action,
			"actor", cmd.Actor, "revision", after.Revision, "version", stored.Version)
		return out, nil
	}
	return nil, ErrBusy
}

// replay returns the stored outcome of an earlier request with the same
// idempotency key, so a double click is applied once.
func (s *Service) replay(ctx context.Context, cmd Command) (*Outcome, error) {
	if cmd.IdempotencyKey == "" {
		return nil, nil
	}
	ch, err := s.Store.FindChange(ctx, cmd.IdempotencyKey)
	if err != nil || ch == nil {
		return nil, err
	}
	if ch.Experiment != cmd.Experiment || ch.Action != cmd.Action {
		return nil, ErrKeyReused
	}
	return &Outcome{Experiment: *ch.After, ConfigVersion: ch.Version, Change: *ch, Replayed: true, Announced: true}, nil
}

// Experiments returns the latest stored definitions (not a server's cached
// copy, which may be a few seconds behind).
func (s *Service) Experiments(ctx context.Context) (*assign.Config, error) {
	return s.Store.Fetch(ctx)
}

// History returns the changes to one experiment, oldest first.
func (s *Service) History(ctx context.Context, key string) ([]assign.Change, error) {
	return s.Store.History(ctx, key)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}
