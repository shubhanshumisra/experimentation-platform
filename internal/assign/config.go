package assign

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// Status of an experiment. Only Running experiments assign units.
type Status string

const (
	StatusDraft   Status = "draft"
	StatusRunning Status = "running"
	StatusStopped Status = "stopped"
)

// Range is a half-open bucket range [Lo, Hi) inside a layer's bucket space.
type Range struct {
	Lo int `json:"lo"`
	Hi int `json:"hi"`
}

// Variant is one arm of an experiment with its relative weight.
type Variant struct {
	Name   string `json:"name"`
	Weight int    `json:"weight"`
}

// Experiment lives in exactly one layer and owns bucket ranges of it.
type Experiment struct {
	Key      string    `json:"key"`
	Layer    string    `json:"layer"`
	Status   Status    `json:"status"`
	Salt     string    `json:"salt"`
	Ranges   []Range   `json:"ranges"`
	Variants []Variant `json:"variants"`
}

// Layer groups experiments that must be mutually exclusive: a unit is in at
// most one experiment per layer because the ranges inside a layer do not
// overlap. Different layers hash with different salts, so membership across
// layers is independent (orthogonal).
type Layer struct {
	Name string `json:"name"`
	Salt string `json:"salt"`
}

// Holdout is the universal control: a global slice of units, chosen with its
// own salt, that is never exposed to any experiment. It is the clean baseline
// to measure the cumulative effect of everything that shipped.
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

// Validate checks structural invariants: known layers, ranges inside the
// bucket space, no overlap within a layer, positive variant weights.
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
	perLayer := map[string][]Range{}
	for _, e := range c.Experiments {
		if e.Key == "" || e.Salt == "" {
			return errors.New("experiment needs a key and a salt")
		}
		if keys[e.Key] {
			return fmt.Errorf("duplicate experiment %q", e.Key)
		}
		keys[e.Key] = true
		if !layers[e.Layer] {
			return fmt.Errorf("experiment %q: unknown layer %q", e.Key, e.Layer)
		}
		if len(e.Variants) == 0 {
			return fmt.Errorf("experiment %q: no variants", e.Key)
		}
		for _, v := range e.Variants {
			if v.Weight <= 0 {
				return fmt.Errorf("experiment %q: variant %q weight must be > 0", e.Key, v.Name)
			}
		}
		for _, r := range e.Ranges {
			if r.Lo < 0 || r.Hi > Buckets || r.Lo >= r.Hi {
				return fmt.Errorf("experiment %q: bad range [%d,%d)", e.Key, r.Lo, r.Hi)
			}
		}
		if e.Status != StatusRunning {
			continue // only running experiments claim buckets
		}
		perLayer[e.Layer] = append(perLayer[e.Layer], e.Ranges...)
	}
	for layer, rs := range perLayer {
		sort.Slice(rs, func(i, j int) bool { return rs[i].Lo < rs[j].Lo })
		for i := 1; i < len(rs); i++ {
			if rs[i].Lo < rs[i-1].Hi {
				return fmt.Errorf("layer %q: overlapping ranges [%d,%d) and [%d,%d)",
					layer, rs[i-1].Lo, rs[i-1].Hi, rs[i].Lo, rs[i].Hi)
			}
		}
	}
	return nil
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
