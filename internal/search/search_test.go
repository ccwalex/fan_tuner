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

func TestShouldCommitUnder(t *testing.T) {
	uRef := []float64{0.5, 0.5}
	cand := []float64{0.38, 0.38}
	if !ShouldCommitUnder(uRef, cand, 0.10, 0, false) {
		t.Fatal("expected commit")
	}
	if ShouldCommitUnder(uRef, cand, 0.10, 0.1, false) {
		t.Fatal("overshoot blocks commit")
	}
	if ShouldCommitUnder(uRef, cand, 0.10, 0, true) {
		t.Fatal("miss blocks commit")
	}
	high := []float64{0.52, 0.38}
	if ShouldCommitUnder(uRef, high, 0.10, 0, false) {
		t.Fatal("duty above ref blocks commit")
	}
	small := []float64{0.44, 0.44}
	if ShouldCommitUnder(uRef, small, 0.10, 0, false) {
		t.Fatal("6% drop should not meet 10% over-target gate")
	}
	if !ShouldCommitUnder(uRef, small, 0.05, 0, false) {
		t.Fatal("6% drop should meet 5% under-target gate")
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
		if !ShouldCommitUnder(uRef, cand, 0.05, 0, false) {
			t.Fatalf("under proposal should meet 5%% under-commit gate seed=%d cand=%v", seed, cand)
		}
		if !ShouldCommitUnder(uRef, cand, 0.10, 0, false) {
			t.Fatalf("under proposal should meet 10%% gate seed=%d cand=%v", seed, cand)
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