package assign

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Action is one admin operation on an experiment.
type Action string

const (
	ActRegister  Action = "register"  // create, status ready
	ActEdit      Action = "edit"      // change arms or behaviours while ready
	ActCancel    Action = "cancel"    // ready -> cancelled
	ActStart     Action = "start"     // ready -> running
	ActSetArm    Action = "set-arm"   // change what one treatment arm receives (ramping)
	ActPause     Action = "pause"     // running -> paused
	ActResume    Action = "resume"    // paused -> running
	ActReshuffle Action = "reshuffle" // new salt: every unit is dealt again
	ActScale     Action = "scale"     // running -> scaled
	ActGraduate  Action = "graduate"  // scaled -> graduated, or running -> graduated
	ActKill      Action = "kill"      // running | paused | scaled -> killed
)

// Actions lists every action, for docs and the RBAC table.
var Actions = []Action{ActRegister, ActEdit, ActCancel, ActStart, ActSetArm, ActPause,
	ActResume, ActReshuffle, ActScale, ActGraduate, ActKill}

// from is the set of statuses each action may start from.
var from = map[Action][]Status{
	ActEdit:      {StatusReady},
	ActCancel:    {StatusReady},
	ActStart:     {StatusReady},
	ActSetArm:    {StatusRunning},
	ActPause:     {StatusRunning},
	ActResume:    {StatusPaused},
	ActReshuffle: {StatusRunning, StatusPaused},
	ActScale:     {StatusRunning},
	ActGraduate:  {StatusRunning, StatusScaled},
	ActKill:      {StatusRunning, StatusPaused, StatusScaled},
}

// Input carries an action's arguments.
type Input struct {
	// Spec is the experiment to register, or the new definition for edit:
	// key, layer, arms, serve and optionally salt.
	Spec *Experiment `json:"spec,omitempty"`
	// Arm and Behaviour are for set-arm.
	Arm       string `json:"arm,omitempty"`
	Behaviour string `json:"behaviour,omitempty"`
	// Winner is for scale, and for graduate straight from running.
	Winner string `json:"winner,omitempty"`
}

// TransitionError is an action that the experiment's status does not allow.
type TransitionError struct {
	Action Action
	From   Status
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("cannot %s an experiment that is %s", e.Action, e.From)
}

// ErrInvalid wraps bad action arguments.
var ErrInvalid = errors.New("invalid")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, a...)...)
}

// Apply is the lifecycle state machine. It returns the experiment after act,
// without touching cur. For register, cur is ignored. Every action bumps the
// revision. Apply checks the experiment on its own; the caller checks the
// rest of the config (layer exists, key is unique).
func Apply(cur Experiment, act Action, in Input) (Experiment, error) {
	if act == ActRegister {
		return register(in.Spec)
	}
	allowed, ok := from[act]
	if !ok {
		return Experiment{}, invalid("unknown action %q", act)
	}
	okFrom := false
	for _, s := range allowed {
		okFrom = okFrom || cur.Status == s
	}
	if !okFrom {
		return Experiment{}, &TransitionError{Action: act, From: cur.Status}
	}
	next := cur.Clone()
	next.Revision++
	switch act {
	case ActEdit:
		e, err := register(in.Spec)
		if err != nil {
			return Experiment{}, err
		}
		if e.Key != cur.Key {
			return Experiment{}, invalid("an edit cannot change the key")
		}
		e.Revision = next.Revision
		if in.Spec.Salt == "" {
			e.Salt = cur.Salt
		}
		next = e
	case ActCancel:
		next.Status = StatusCancelled
	case ActStart, ActResume:
		next.Status = StatusRunning
	case ActPause:
		next.Status = StatusPaused
	case ActSetArm:
		if in.Arm == ArmControl {
			return Experiment{}, invalid("control always serves the baseline %q; register a new experiment to change it", cur.Baseline)
		}
		if _, ok := cur.Serve[in.Arm]; !ok {
			return Experiment{}, invalid("experiment %q has no arm %q (arms: %v)", cur.Key, in.Arm, ArmNames(cur.Arms))
		}
		if strings.TrimSpace(in.Behaviour) == "" {
			return Experiment{}, invalid("behaviour is required")
		}
		next.Serve[in.Arm] = in.Behaviour
	case ActReshuffle:
		next.Salt = fmt.Sprintf("%s-r%d", cur.Key, next.Revision)
	case ActScale:
		if err := liveWinner(cur, in.Winner); err != nil {
			return Experiment{}, err
		}
		next.Status, next.Winner = StatusScaled, in.Winner
	case ActGraduate:
		if cur.Status == StatusRunning { // scale and graduate in one step
			if err := liveWinner(cur, in.Winner); err != nil {
				return Experiment{}, err
			}
			next.Winner = in.Winner
		} else if in.Winner != "" && in.Winner != cur.Winner {
			return Experiment{}, invalid("graduate rolls out the scaled winner %q, not %q", cur.Winner, in.Winner)
		}
		next.Status = StatusGraduated
	case ActKill:
		next.Status = StatusKilled
	}
	if err := next.Validate(); err != nil {
		return Experiment{}, invalid("%v", err)
	}
	return next, nil
}

// liveWinner: the winner must be what some arm receives right now, so nothing
// untested is ever rolled out.
func liveWinner(e Experiment, w string) error {
	if w == "" {
		return invalid("winner is required")
	}
	for _, a := range ArmNames(e.Arms) {
		if e.Serve[a] == w {
			return nil
		}
	}
	return invalid("winner %q is not served by any arm of %q", w, e.Key)
}

func register(spec *Experiment) (Experiment, error) {
	if spec == nil {
		return Experiment{}, invalid("spec is required")
	}
	e := Experiment{
		Key: spec.Key, Layer: spec.Layer, Status: StatusReady, Salt: spec.Salt,
		Arms: spec.Arms, Revision: 1, Serve: map[string]string{},
	}
	for k, v := range spec.Serve {
		e.Serve[k] = v
	}
	if e.Salt == "" {
		e.Salt = e.Key + "-r1"
	}
	e.Baseline = e.Serve[ArmControl]
	if err := e.Validate(); err != nil {
		return Experiment{}, invalid("%v", err)
	}
	return e, nil
}

// Change records why a config version exists: who did what to which
// experiment, why, and the experiment before and after. Every version written
// by the admin API carries one, so the version history is the audit log.
type Change struct {
	Version        int64       `json:"version"`
	Experiment     string      `json:"experiment"`
	Action         Action      `json:"action"`
	Actor          string      `json:"actor"`
	Reason         string      `json:"reason"`
	IdempotencyKey string      `json:"idempotencyKey,omitempty"`
	At             time.Time   `json:"at"`
	Before         *Experiment `json:"before,omitempty"`
	After          *Experiment `json:"after"`
}

// ChangeStore is a config store that also keeps the change behind each
// version. SaveChange needs an explicit version (current + 1): it returns
// ErrVersionConflict when another writer got there first, or when another
// change already used the same idempotency key.
type ChangeStore interface {
	Source
	SaveChange(ctx context.Context, cfg *Config, ch Change) (*Config, error)
	// History returns the changes to one experiment, oldest first.
	History(ctx context.Context, experiment string) ([]Change, error)
	// FindChange returns the change saved with this idempotency key, or nil.
	FindChange(ctx context.Context, idempotencyKey string) (*Change, error)
}
