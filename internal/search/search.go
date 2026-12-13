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
	Proposed   bool // under trials: single proposal held for settle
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

// SuggestTrial proposes the next duty vector (or returns frozen candidate for under trials).
func (s *State) SuggestTrial() []float64 {
	if s.Mode == TrialUnder && s.Proposed {
		return append([]float64(nil), s.UCandidate...)
	}
	n := len(s.URef)
	out := append([]float64(nil), s.UCandidate...)
	step := exploreStep * s.Aggression
	switch s.Mode {
	case TrialOver:
		if s.RNG.Float64() < 0.4 {
			for i := range out {
				out[i] = clampGroup(out[i]+step*2, s.minAt(i))
			}
		} else {
			g := s.RNG.Intn(n)
			out[g] = clampGroup(out[g]+step*3, s.minAt(g))
		}
	case TrialUnder:
		down := underStep * s.Aggression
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

// ShouldCommitUnder applies commit rules for under-target step-down trials.
func ShouldCommitUnder(uRef, candidate []float64, thresh float64, overshoot float64, miss bool) bool {
	if miss || overshoot > 0 {
		return false
	}
	return ShouldCommit(uRef, candidate, thresh) && DutiesNotAboveRef(uRef, candidate)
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