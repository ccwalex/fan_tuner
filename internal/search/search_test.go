package search

import (
	"testing"
)

func TestSuggestTrialUnderNeverIncreases(t *testing.T) {
	uRef := []float64{0.5, 0.6, 0.4, 0.55, 0.7}
	for seed := int64(0); seed < 50; seed++ {
		s := NewState(uRef, 1, seed, TrialUnder, nil)
		for i := 0; i < 5; i++ {
			cand := s.SuggestTrial()
			if i > 0 {
				if cand[0] != s.UCandidate[0] || cand[1] != s.UCandidate[1] {
					t.Fatalf("under trial should freeze after first proposal seed=%d", seed)
				}
			}
			for j, u := range uRef {
				if cand[j] > u+1e-9 {
					t.Fatalf("group %d increased: %f -> %f seed=%d", j, u, cand[j], seed)
				}
			}
		}
	}
}

func TestSuggestTrialOverCanIncrease(t *testing.T) {
	uRef := []float64{0.3, 0.3}
	s := NewState(uRef, 1, 1, TrialOver, nil)
	raised := false
	for i := 0; i < 20; i++ {
		cand := s.SuggestTrial()
		for j, u := range uRef {
			if cand[j] > u {
				raised = true
			}
		}
	}
	if !raised {
		t.Fatal("over mode should sometimes raise duties")
	}
}

func TestSuggestTrialOverHoldsProposal(t *testing.T) {
	uRef := []float64{0.3, 0.3, 0.3}
	for seed := int64(0); seed < 50; seed++ {
		s := NewState(uRef, 1, seed, TrialOver, nil)
		first := s.SuggestTrial()
		if !s.Proposed {
			t.Fatalf("over trial should mark its proposal as held seed=%d", seed)
		}
		for i := 0; i < 5; i++ {
			cand := s.SuggestTrial()
			for j := range first {
				if cand[j] != first[j] {
					t.Fatalf("over trial should hold one proposal for the settle window seed=%d", seed)
				}
			}
		}
	}
}

func TestSuggestTrialOverEscalatesAfterFailures(t *testing.T) {
	uRef := []float64{0.3, 0.3, 0.3, 0.3, 0.3}
	s := NewState(uRef, 1, 3, TrialOver, nil)
	s.FailStreak = 4
	cand := s.SuggestTrial()
	delta := 0.0
	for j, u := range uRef {
		if d := cand[j] - u; d > delta {
			delta = d
		}
	}
	if delta < 0.15-1e-9 {
		t.Fatalf("fail streak should scale the step up, got delta %f", delta)
	}
}

func TestEvaluateOverStep(t *testing.T) {
	uRef := []float64{0.4, 0.4}
	cand := []float64{0.52, 0.52}
	if got := EvaluateOverStep(uRef, cand, 0.10, 0.5, 0.6, 1); got != OverCommit {
		t.Fatal("improved overshoot should commit an up step")
	}
	if got := EvaluateOverStep(uRef, cand, 0.10, 0.7, 0.6, 1); got != OverFlipDown {
		t.Fatal("worsened overshoot should flip to a down test")
	}
	if got := EvaluateOverStep(uRef, cand, 0.10, 0.6, 0.6, 1); got != OverFlipDown {
		t.Fatal("equal overshoot should flip to a down test")
	}
	if got := EvaluateOverStep(uRef, cand, 0.10, 0.6, 0.6, -1); got != OverCommit {
		t.Fatal("equal overshoot should commit a down step (quieter at equal comfort)")
	}
	if got := EvaluateOverStep(uRef, cand, 0.10, 0.8, 0.6, -1); got != OverConverged {
		t.Fatal("much worse overshoot should converge on the incumbent")
	}
	small := []float64{0.46, 0.46}
	if got := EvaluateOverStep(uRef, small, 0.10, 0.5, 0.6, 1); got != OverEscalate {
		t.Fatal("improving but below-threshold step should escalate")
	}
	if got := EvaluateOverStep(uRef, small, 0.10, 0.7, 0.6, 1); got != OverFlipDown {
		t.Fatal("worsening below-threshold step should flip down")
	}
}

func TestSuggestTrialUnderHoldsProposal(t *testing.T) {
	uRef := []float64{0.6, 0.6}
	for seed := int64(0); seed < 30; seed++ {
		s := NewState(uRef, 1, seed, TrialUnder, nil)
		first := s.SuggestTrial()
		for i := 0; i < 4; i++ {
			cand := s.SuggestTrial()
			for j := range first {
				if cand[j] != first[j] {
					t.Fatalf("under trial should hold one proposal seed=%d", seed)
				}
			}
		}
	}
}

// TestSuggestTrialZeroAggressionStillSteps guards the silent-search-killer:
// with the feedback-defaulted aggression of 1, an under proposal must differ
// from the incumbent so step-down can actually happen.
func TestSuggestTrialZeroAggressionStillSteps(t *testing.T) {
	uRef := []float64{0.8, 0.8, 0.8, 0.8, 0.8}
	for seed := int64(0); seed < 30; seed++ {
		s := NewState(uRef, 1, seed, TrialUnder, nil)
		cand := s.SuggestTrial()
		same := true
		for j := range cand {
			if cand[j] != uRef[j] {
				same = false
			}
		}
		if same {
			t.Fatalf("under proposal equals incumbent at default aggression, seed=%d", seed)
		}
	}
}

func TestPickTrialMode(t *testing.T) {
	if PickTrialMode(true, false, true) != TrialOver {
		t.Fatal("miss wins over under")
	}
	if PickTrialMode(false, true, true) != TrialOver {
		t.Fatal("hot wins over under")
	}
	if PickTrialMode(false, false, true) != TrialUnder {
		t.Fatal("under when cool")
	}
	if PickTrialMode(false, false, false) != TrialExplore {
		t.Fatal("explore when not under")
	}
}

func TestSuggestTrialUnderStepsEnoughToCommit(t *testing.T) {
	uRef := []float64{0.60, 0.60, 0.60, 0.60, 0.75}
	for seed := int64(0); seed < 80; seed++ {
		s := NewState(uRef, 1, seed, TrialUnder, nil)
		cand := s.SuggestTrial()
		if !ShouldCommit(uRef, cand, 0.05) {
			t.Fatalf("under proposal should meet 5%% under-commit gate seed=%d cand=%v", seed, cand)
		}
		if !ShouldCommit(uRef, cand, 0.10) {
			t.Fatalf("under proposal should meet 10%% gate seed=%d cand=%v", seed, cand)
		}
		if !DutiesNotAboveRef(uRef, cand) {
			t.Fatalf("under proposal should never exceed the reference seed=%d cand=%v", seed, cand)
		}
	}
}

func TestSuggestTrialRespectsMinPWM(t *testing.T) {
	uRef := []float64{0.05, 0.05}
	mins := []float64{0.2, 0}
	s := NewState(uRef, 1, 42, TrialUnder, mins)
	for i := 0; i < 30; i++ {
		cand := s.SuggestTrial()
		if cand[0] < 0.2-1e-9 {
			t.Fatalf("group 0 below min_pwm: %v", cand[0])
		}
	}
}

func TestDutiesNotAboveRef(t *testing.T) {
	uRef := []float64{0.5, 0.6}
	if !DutiesNotAboveRef(uRef, []float64{0.5, 0.6}) {
		t.Fatal("equal should pass")
	}
	if DutiesNotAboveRef(uRef, []float64{0.51, 0.6}) {
		t.Fatal("above ref should fail")
	}
	if !DutiesNotAboveRef(uRef, []float64{0.5, 0.59}) {
		t.Fatal("below ref should pass")
	}
}
