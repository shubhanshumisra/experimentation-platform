package assign

// Assignment is the outcome of evaluating one experiment for one unit.
type Assignment struct {
	Experiment string `json:"experiment"`
	Layer      string `json:"layer"`
	Variant    string `json:"variant"`
	// Bucket is the unit's bucket in the experiment's layer (for debugging).
	Bucket int `json:"bucket"`
}

// Result is the full evaluation of a unit against a config.
type Result struct {
	Unit          string       `json:"unit"`
	ConfigVersion int64        `json:"configVersion"`
	InHoldout     bool         `json:"inHoldout"`
	Assignments   []Assignment `json:"assignments"`
}

// InHoldout reports whether the unit is in the universal-control holdout.
func (c *Config) InHoldout(unit string) bool {
	if c.Holdout.Bps == 0 {
		return false
	}
	return Bucket(c.Holdout.Salt, unit) < c.Holdout.Bps
}

// Evaluate assigns a unit to every running experiment it falls into.
// It is pure: the same (config, unit) always yields the same result, with no
// state kept per unit anywhere. That is what makes assignment stateless and
// horizontally scalable, and what makes exposure logging the source of truth
// for "who actually saw what".
func (c *Config) Evaluate(unit string) Result {
	res := Result{Unit: unit, ConfigVersion: c.Version}
	if c.InHoldout(unit) {
		res.InHoldout = true
		return res
	}
	salts := make(map[string]string, len(c.Layers))
	for _, l := range c.Layers {
		salts[l.Name] = l.Salt
	}
	for i := range c.Experiments {
		e := &c.Experiments[i]
		if e.Status != StatusRunning {
			continue
		}
		b := Bucket(salts[e.Layer], unit)
		if !e.contains(b) {
			continue
		}
		res.Assignments = append(res.Assignments, Assignment{
			Experiment: e.Key,
			Layer:      e.Layer,
			Variant:    e.variantFor(unit),
			Bucket:     b,
		})
	}
	return res
}

// Assign evaluates a single experiment. ok is false when the unit is in the
// holdout, the experiment is unknown/not running, or the unit is outside its
// bucket ranges.
func (c *Config) Assign(expKey, unit string) (Assignment, bool) {
	for _, a := range c.Evaluate(unit).Assignments {
		if a.Experiment == expKey {
			return a, true
		}
	}
	return Assignment{}, false
}

func (e *Experiment) contains(b int) bool {
	for _, r := range e.Ranges {
		if b >= r.Lo && b < r.Hi {
			return true
		}
	}
	return false
}

// variantFor picks the arm with a hash that is independent of the layer
// bucket, so growing an experiment's ranges (ramping it up) keeps every
// already-assigned unit in the same arm.
func (e *Experiment) variantFor(unit string) string {
	total := 0
	for _, v := range e.Variants {
		total += v.Weight
	}
	b := Bucket(e.Key+"/"+e.Salt, unit)
	// Scale the bucket into weight space, then walk the arms.
	x := b * total / Buckets
	acc := 0
	for _, v := range e.Variants {
		acc += v.Weight
		if x < acc {
			return v.Name
		}
	}
	return e.Variants[len(e.Variants)-1].Name
}
