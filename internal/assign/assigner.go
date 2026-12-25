package assign

// Assignment is what one experiment gives one unit.
type Assignment struct {
	Experiment string `json:"experiment"`
	Layer      string `json:"layer"`
	Status     Status `json:"status"`
	// Arm is the unit's arm (control, A, B, C), or "holdout" for universal
	// control. It never changes while the experiment keeps its salt.
	Arm string `json:"arm"`
	// Behaviour is what the application should show this unit now.
	Behaviour string `json:"behaviour"`
	// Tracked is true only while the experiment runs and the unit is in an
	// arm: the application logs an exposure only for tracked assignments, so
	// paused, scaled or killed periods never enter the comparison.
	Tracked bool `json:"tracked"`
	// Revision of the experiment that produced this answer.
	Revision int64 `json:"revision"`
	// Bucket is the unit's hash bucket in this experiment (for debugging).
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

// Evaluate answers every live experiment for a unit. Ready and cancelled
// experiments give no answer, so the application uses its built-in fallback.
//
// It is pure: the same (config, unit) always yields the same result, with no
// state kept per unit anywhere. That is what makes assignment stateless and
// horizontally scalable, and what lets an analyst recompute any unit's arm
// later from the config history.
func (c *Config) Evaluate(unit string) Result {
	inHoldout := c.InHoldout(unit)
	res := Result{Unit: unit, ConfigVersion: c.Version, InHoldout: inHoldout}
	// One allocation per call: the result slice, sized once.
	res.Assignments = make([]Assignment, 0, len(c.Experiments))
	for i := range c.Experiments {
		e := &c.Experiments[i]
		if e.Status == StatusReady || e.Status == StatusCancelled {
			continue
		}
		b := armBucket(c.layerSalt(e.Layer), e.Salt, unit)
		arm := ArmHoldout
		if !inHoldout {
			arm = ArmNames(e.Arms)[b*e.Arms/Buckets]
		}
		res.Assignments = append(res.Assignments, Assignment{
			Experiment: e.Key,
			Layer:      e.Layer,
			Status:     e.Status,
			Arm:        arm,
			Behaviour:  e.behaviourFor(arm),
			Tracked:    e.Status == StatusRunning && arm != ArmHoldout,
			Revision:   e.Revision,
			Bucket:     b,
		})
	}
	return res
}

// layerSalt looks a layer up by name. A config has a handful of layers, so a
// scan is cheaper than building a map on every call.
func (c *Config) layerSalt(name string) string {
	for i := range c.Layers {
		if c.Layers[i].Name == name {
			return c.Layers[i].Salt
		}
	}
	return ""
}

// behaviourFor is the whole serving rule of the lifecycle:
//
//	status     arm units          universal control
//	running    their arm's        baseline
//	paused     baseline           baseline
//	scaled     winner             baseline
//	graduated  winner             winner
//	killed     baseline           baseline
//
// Control always serves the baseline (lifecycle.go refuses to change it), so
// "control's current behaviour" and "the original baseline" never differ and a
// kill is always a true rollback.
func (e *Experiment) behaviourFor(arm string) string {
	switch e.Status {
	case StatusRunning:
		if arm == ArmHoldout {
			return e.Baseline
		}
		return e.Serve[arm]
	case StatusScaled:
		if arm == ArmHoldout {
			return e.Baseline
		}
		return e.Winner
	case StatusGraduated:
		return e.Winner
	default: // paused, killed
		return e.Baseline
	}
}

// Assign evaluates a single experiment. ok is false when the experiment is
// unknown, ready or cancelled.
func (c *Config) Assign(expKey, unit string) (Assignment, bool) {
	for _, a := range c.Evaluate(unit).Assignments {
		if a.Experiment == expKey {
			return a, true
		}
	}
	return Assignment{}, false
}
