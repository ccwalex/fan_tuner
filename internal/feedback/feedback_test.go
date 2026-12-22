package feedback

import (
	"testing"

	"github.com/alexpy/fan_optimizer/internal/config"
)

// TestNewDefaultsZeroKnobs guards against a missing human.json silently
// disabling search: zero aggression zeroes every trial step.
func TestNewDefaultsZeroKnobs(t *testing.T) {
	s := New(config.HumanConfig{})
	if s.H.SearchAggression != 1 {
		t.Fatalf("SearchAggression = %f, want defaulted 1", s.H.SearchAggression)
	}
	if s.H.NoiseWeight != 1 {
		t.Fatalf("NoiseWeight = %f, want defaulted 1", s.H.NoiseWeight)
	}
	s = New(config.HumanConfig{SearchAggression: 2, NoiseWeight: 0.5})
	if s.H.SearchAggression != 2 || s.H.NoiseWeight != 0.5 {
		t.Fatal("explicit values must not be overwritten")
	}
}
