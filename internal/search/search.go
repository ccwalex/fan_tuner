package search

import (
	"math"
	"math/rand"

	"github.com/alexpy/fan_optimizer/internal/config"
	"github.com/alexpy/fan_optimizer/internal/profile"
)

// TrialMode selects step-up, step-down, or mixed exploration.
type TrialMode int

const (
	TrialOver TrialMode = iota
	TrialUnder
	TrialExplore
)

// State tracks an in-progress trial.
type State struct {
	Active     bool
	URef       []float64
	UCandidate []float64
	MinPWM     []float64 // per-group duty floor 0..1
	Mode       TrialMode
	Aggression float64
	RNG        *rand.Rand
	Proposed   bool // over/under trials: single proposal held for settle
	// Phase is the over-trial A/B phase: 0 holds the base duty vector, 1
	// holds the candidate. Each phase lasts one settle window so the commit
	// decision compares two measured states instead of a transient against a
	// counterfactual.
	Phase int
	// BaseOS is the target overshoot measured at the end of the base phase.
	BaseOS float64
	// Dir is the over-trial step direction: +1 steps up (more cooling),
	// -1 steps down (quieter) to test whether the incumbent level is still
	// needed.
	Dir int
	// StepScale shrinks the under-trial step after a failed probe, so the
	// descent converges on the quietest safe level instead of retrying a
	// too-deep step forever.
	StepScale float64
	// Extends counts how many extra settle windows an under candidate has
	// been observed for while its temps were still moving toward
	// equilibrium.
	Extends int
	// FailStreak counts consecutive over trials that failed to improve;
	// it scales the next over step so a too-small step cannot stall.
	FailStreak int
}

// NewState starts search around uRef.
func NewState(uRef []float64, aggression float64, seed int64, mode TrialMode, minPWM []float64) *State {
	u := append([]float64(nil), uRef...)
	u = applyMinPWM(u, minPWM)
	return &State{
		URef:       uRef,
		UCandidate: u,
		MinPWM:     minPWM,
		Mode:       mode,
		Aggression: aggression,
		RNG:        rand.New(rand.NewSource(seed)),
		Dir:        1,
	}
}

// PickTrialMode chooses over / under / explore. Callers must not start an
// under search during the under-trial cooldown; this helper only maps flags.
func PickTrialMode(miss, hot, under bool) TrialMode {
	if miss || hot {
		return TrialOver
	}
	if under {
		return TrialUnder
	}
	return TrialExplore
}

const (
	exploreStep = 0.05
	// underStep is sized to meet the default over-target commit gate (10%) so
	// a single held under-proposal can persist into the profile.
	underStep = 0.10
)

// SuggestTrial proposes the next duty vector. Over and under trials hold a
// single proposal for the whole settle window so exactly one duty level is
// tested per trial; explore keeps stepping each tick.
func (s *State) SuggestTrial() []float64 {
	if s.Mode != TrialExplore && s.Proposed {
		return append([]float64(nil), s.UCandidate...)
	}
	n := len(s.URef)
	out := append([]float64(nil), s.UCandidate...)
	step := exploreStep * s.Aggression
	switch s.Mode {
	case TrialOver:
		// Escalation exists to punch through when climbing fails to cool;
		// a quieter probe must never inherit it, or a failed climb hands
		// the next trial an oversized down-step and the loop sawtooths.
		esc := 1 + 0.5*float64(s.FailStreak)
		if s.Dir < 0 {
			esc = 1
		}
		up := step * esc * float64(s.Dir)
		if s.RNG.Float64() < 0.4 {
			for i := range out {
				out[i] = clampGroup(out[i]+up*2, s.minAt(i))
			}
		} else {
			g := s.RNG.Intn(n)
			out[g] = clampGroup(out[g]+up*3, s.minAt(g))
		}
		s.Proposed = true
	case TrialUnder:
		scale := s.StepScale
		if scale <= 0 {
			scale = 1
		}
		down := underStep * s.Aggression * scale
		if s.RNG.Float64() < 0.5 {
			for i := range out {
				out[i] = clampGroup(out[i]-down, s.minAt(i))
			}
		} else {
			g := s.RNG.Intn(n)
			out[g] = clampGroup(out[g]-down*1.5, s.minAt(g))
		}
		s.Proposed = true
	default:
		switch s.RNG.Intn(3) {
		case 0:
			g := s.RNG.Intn(n)
			out[g] = clampGroup(out[g]+s.RNG.NormFloat64()*step, s.minAt(g))
		case 1:
			g1 := s.RNG.Intn(n)
			g2 := s.RNG.Intn(n)
			if g1 != g2 {
				d := step * 2
				out[g1] = clampGroup(out[g1]+d, s.minAt(g1))
				out[g2] = clampGroup(out[g2]-d*0.5, s.minAt(g2))
			}
		default:
			for i := range out {
				out[i] = clampGroup(out[i]-step*0.5, s.minAt(i))
			}
		}
	}
	out = applyMinPWM(out, s.MinPWM)
	s.UCandidate = out
	return out
}

// Score evaluates trial temps vs targets (lower is better). Uses chip-ambient if tAmb>0.
func Score(temps map[string]float64, targets config.TempTargets, tAmb, noiseWeight, rpmSum float64, agg float64) (overshoot float64, quiet float64) {
	effective := config.TempTargets{
		CPU:  targets.CPU - agg,
		GPU0: targets.GPU0 - agg,
		GPU1: targets.GPU1 - agg,
	}
	checks := map[string]float64{"cpu": effective.CPU, "gpu0": effective.GPU0, "gpu1": effective.GPU1}
	for key, limit := range checks {
		if tv, ok := temps[key]; ok {
			v := tv
			if tAmb > 0 {
				v = tv - tAmb*0.5
				limit -= tAmb * 0.1
			}
			if v > limit {
				overshoot += v - limit
			}
		}
	}
	quiet = noiseWeight * rpmSum / 1000
	return overshoot, quiet
}

// ScoreRaw is Score without chip-ambient compensation: plain overshoot
// against the aggression-adjusted targets, matching the raw MissTarget and
// UnderTarget checks that gate the trials. Trial commit criteria must use
// this — with the compensated score, any state below target+8°C reads as
// zero overshoot, so step-down trials would ratchet straight past the
// configured target and oscillate around the compensated boundary instead
// of settling.
func ScoreRaw(temps map[string]float64, targets config.TempTargets, noiseWeight, rpmSum float64, agg float64) (overshoot float64, quiet float64) {
	checks := map[string]float64{
		"cpu":  targets.CPU - agg,
		"gpu0": targets.GPU0 - agg,
		"gpu1": targets.GPU1 - agg,
	}
	for key, limit := range checks {
		if tv, ok := temps[key]; ok && tv > limit {
			overshoot += tv - limit
		}
	}
	quiet = noiseWeight * rpmSum / 1000
	return overshoot, quiet
}

// ShouldCommit if candidate moved enough from uRef.
func ShouldCommit(uRef, candidate []float64, thresh float64) bool {
	const eps = 1e-9
	return profile.MaxPWMDelta(uRef, candidate)+eps >= thresh
}

// DutiesNotAboveRef true if no group duty exceeds the cell reference.
func DutiesNotAboveRef(uRef, candidate []float64) bool {
	if len(uRef) != len(candidate) {
		return false
	}
	for i := range uRef {
		if candidate[i] > uRef[i]+1e-9 {
			return false
		}
	}
	return true
}

// OverOutcome classifies the result of an over-target A/B candidate phase.
type OverOutcome int

const (
	// OverCommit: the tested step improved on the base phase and moved at
	// least thresh; commit it as the cell's new reference.
	OverCommit OverOutcome = iota
	// OverEscalate: right direction, but the step shrank below the commit
	// gate once clamped; retry the same direction with a bigger step.
	OverEscalate
	// OverFlipDown: stepping up bought nothing measurable; test whether the
	// incumbent level is still needed.
	OverFlipDown
	// OverConverged: stepping down is measurably worse; the incumbent is the
	// converged regime.
	OverConverged
)

// EvaluateOverStep scores an over A/B candidate against its base phase.
// Stepping up commits only on a strict overshoot improvement; stepping down
// commits while the overshoot does not meaningfully worsen, so quieter
// levels are preferred at equal comfort.
func EvaluateOverStep(uRef, candidate []float64, thresh, osCand, osBase float64, dir int) OverOutcome {
	improved := osCand < osBase
	if dir < 0 {
		improved = osCand <= osBase+0.1
	}
	if !ShouldCommit(uRef, candidate, thresh) {
		if improved {
			return OverEscalate
		}
		if dir > 0 {
			return OverFlipDown
		}
		return OverConverged
	}
	if improved {
		return OverCommit
	}
	if dir > 0 {
		return OverFlipDown
	}
	return OverConverged
}

func (s *State) minAt(i int) float64 {
	if i < 0 || i >= len(s.MinPWM) {
		return 0
	}
	return s.MinPWM[i]
}

func clampGroup(v, min float64) float64 {
	v = math.Max(0, math.Min(1, v))
	if v < min {
		return min
	}
	return v
}

func applyMinPWM(out, mins []float64) []float64 {
	if len(mins) == 0 {
		return out
	}
	for i := range out {
		out[i] = clampGroup(out[i], minAt(mins, i))
	}
	return out
}

func minAt(mins []float64, i int) float64 {
	if i < 0 || i >= len(mins) {
		return 0
	}
	return mins[i]
}
