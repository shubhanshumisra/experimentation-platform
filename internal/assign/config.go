package assign

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
)

// Status of an experiment. Its lifecycle (see lifecycle.go):
//
//	ready -> running <-> paused
//	running -> scaled -> graduated     (or running -> graduated in one step)
//	running | paused | scaled -> killed
//	ready -> cancelled
type Status string

const (
	StatusReady     Status = "ready"     // registered; nobody is in it
	StatusRunning   Status = "running"   // arms get their behaviours
	StatusPaused    Status = "paused"    // everyone gets the baseline; arms are kept
	StatusScaled    Status = "scaled"    // everyone but universal control gets the winner
	StatusGraduated Status = "graduated" // everyone gets the winner, universal control too
	StatusKilled    Status = "killed"    // everyone gets the original baseline, for good
	StatusCancelled Status = "cancelled" // never started
)

var knownStatus = map[Status]bool{
	StatusReady: true, StatusRunning: true, StatusPaused: true, StatusScaled: true,
	StatusGraduated: true, StatusKilled: true, StatusCancelled: true,
}

// Arm names, in the order units are dealt to them. An experiment has either
// two arms (control, A) or four (control, A, B, C), split equally.
const ArmControl = "control"

// ArmHoldout is reported for units in the universal control.
const ArmHoldout = "holdout"

var armNames = [4]string{ArmControl, "A", "B", "C"}

// ArmNames returns the arms of an experiment with n arms.
func ArmNames(n int) []string { return armNames[:n] }

// Experiment is one test. Units are dealt to its arms by a hash of the unit
// with the experiment's own salt, so every experiment shuffles units
// independently of the others. What each arm receives (its behaviour) is a
// setting: ramping, pausing, scaling and killing change only that mapping and
// never move a unit to another arm.
type Experiment struct {
	Key    string `json:"key"`
	Layer  string `json:"layer"`
	Status Status `json:"status"`
	// Salt seeds the arm hash. Changing it (reshuffle) deals everyone again.
	Salt string `json:"salt"`
	// Arms is 2 or 4.
	Arms int `json:"arms"`
	// Serve maps every arm to the behaviour it receives while running.
	Serve map[string]string `json:"serve"`
	// Baseline is control's behaviour at registration: what universal
	// control gets until graduation, and what a kill rolls everyone back to.
	Baseline string `json:"baseline"`
	// Winner is the behaviour rolled out by scale or graduate.
	Winner string `json:"winner,omitempty"`
	// Revision counts the changes to this experiment. Admin actions must name
	// the revision they were made against, so a stale edit is refused.
	Revision int64 `json:"revision"`
}

// Layer is a named group of experiments (a product area such as onboarding
// or pricing). Its salt is part of every arm hash in it, so changing a layer
// salt reshuffles all of its experiments at once.
type Layer struct {
	Name string `json:"name"`
	Salt string `json:"salt"`
}

// Holdout is the universal control: a global slice of units, chosen with its
// own salt, kept on every experiment's baseline until that experiment
// graduates. It shows what the product looks like without the winners.
type Holdout struct {
	Salt string `json:"salt"`
	// Bps is the holdout size in basis points of the bucket space (0..10000).
	Bps int `json:"bps"`
}

// Config is the versioned assignment configuration. Versions are monotonic;
// SDKs ignore anything older than what they already hold.
type Config struct {
	Version     int64        `json:"version"`
	Holdout     Holdout      `json:"holdout"`
	Layers      []Layer      `json:"layers"`
	Experiments []Experiment `json:"experiments"`
}

var keyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,63}$`)

// ValidKey reports whether k can name an experiment (it appears in URLs).
func ValidKey(k string) bool { return keyRE.MatchString(k) }

// Validate checks the invariants of one experiment on its own.
func (e *Experiment) Validate() error {
	if !ValidKey(e.Key) {
		return fmt.Errorf("experiment key %q: use 1-64 lowercase letters, digits or _", e.Key)
	}
	if e.Salt == "" {
		return fmt.Errorf("experiment %q: no salt", e.Key)
	}
	if !knownStatus[e.Status] {
		return fmt.Errorf("experiment %q: unknown status %q", e.Key, e.Status)
	}
	if e.Arms != 2 && e.Arms != 4 {
		return fmt.Errorf("experiment %q: arms must be 2 or 4, got %d", e.Key, e.Arms)
	}
	if len(e.Serve) != e.Arms {
		return fmt.Errorf("experiment %q: serve must name exactly the arms %v", e.Key, ArmNames(e.Arms))
	}
	for _, a := range ArmNames(e.Arms) {
		if e.Serve[a] == "" {
			return fmt.Errorf("experiment %q: arm %q has no behaviour", e.Key, a)
		}
	}
	if e.Baseline == "" {
		return fmt.Errorf("experiment %q: no baseline", e.Key)
	}
	if (e.Status == StatusScaled || e.Status == StatusGraduated) && e.Winner == "" {
		return fmt.Errorf("experiment %q: %s without a winner", e.Key, e.Status)
	}
	return nil
}

// Validate checks structural invariants: known layers, unique keys, valid
// experiments.
func (c *Config) Validate() error {
	if c.Holdout.Bps < 0 || c.Holdout.Bps > Buckets {
		return fmt.Errorf("holdout bps %d outside [0,%d]", c.Holdout.Bps, Buckets)
	}
	layers := map[string]bool{}
	for _, l := range c.Layers {
		if l.Name == "" || l.Salt == "" {
			return errors.New("layer needs a name and a salt")
		}
		if layers[l.Name] {
			return fmt.Errorf("duplicate layer %q", l.Name)
		}
		layers[l.Name] = true
	}
	keys := map[string]bool{}
	for i := range c.Experiments {
		e := &c.Experiments[i]
		if err := e.Validate(); err != nil {
			return err
		}
		if keys[e.Key] {
			return fmt.Errorf("duplicate experiment %q", e.Key)
		}
		keys[e.Key] = true
		if !layers[e.Layer] {
			return fmt.Errorf("experiment %q: unknown layer %q", e.Key, e.Layer)
		}
	}
	return nil
}

// Find returns the index of the experiment with key k, or -1.
func (c *Config) Find(k string) int {
	for i := range c.Experiments {
		if c.Experiments[i].Key == k {
			return i
		}
	}
	return -1
}

// Clone is a deep copy, so an edit never changes a config that servers are
// already reading.
func (c *Config) Clone() *Config {
	cp := *c
	cp.Layers = append([]Layer(nil), c.Layers...)
	cp.Experiments = make([]Experiment, len(c.Experiments))
	for i, e := range c.Experiments {
		cp.Experiments[i] = e.Clone()
	}
	return &cp
}

// Clone is a deep copy of the experiment.
func (e Experiment) Clone() Experiment {
	cp := e
	cp.Serve = make(map[string]string, len(e.Serve))
	for k, v := range e.Serve {
		cp.Serve[k] = v
	}
	return cp
}

// Marshal / Unmarshal are the wire format for the config store and pub/sub.
func (c *Config) Marshal() ([]byte, error) { return json.Marshal(c) }

func Unmarshal(b []byte) (*Config, error) {
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}
