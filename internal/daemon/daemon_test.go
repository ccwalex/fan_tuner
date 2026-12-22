package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexpy/fan_optimizer/internal/config"
	"github.com/alexpy/fan_optimizer/internal/feedback"
	"github.com/alexpy/fan_optimizer/internal/profile"
	"github.com/alexpy/fan_optimizer/internal/sensors"
)

// TestSimSettlesOnLearnedRegime drives the full control loop against the
// thermal sim at a fixed load the seed knot cannot cool. The step-up ratchet
// must converge: duties stabilize near the required level, temps stay under
// the hard cap, and the profile commits the learned regime as knots.
func TestSimSettlesOnLearnedRegime(t *testing.T) {
	dir := t.TempDir()
	cfg := config.GroupsConfig{
		Groups: []config.GroupPWM{
			{Name: "a"},
			{Name: "b"},
			{Name: "c"},
			{Name: "d"},
			{Name: "cpu", MinPWM: 0.2},
		},
		TDPWatts:        config.TDPLimits{CPU: 250, GPU0: 450, GPU1: 450},
		TempTargetsC:    config.TempTargets{CPU: 75, GPU0: 78, GPU1: 78},
		TempHardCapC:    config.TempTargets{CPU: 95, GPU0: 83, GPU1: 83},
		StableSec:       0.02,
		SettleSec:       0.04,
		TickHz:          0.5,
		SocketPath:      filepath.Join(dir, "fan-daemon.sock"),
		DataDir:         dir,
		CommitPWMThresh: 0.10,
	}
	cfg.Defaults()

	be := sensors.NewSim(cfg, 7)
	prof, err := profile.NewProfile(dir)
	if err != nil {
		t.Fatal(err)
	}
	d := New(cfg, config.GPUCurveConfig{Mode: "curve"}, prof, feedback.New(config.HumanConfig{}), be)
	be.SetSimLoad(0.6, 0.5, 0.4)

	ctx := context.Background()
	type sample struct {
		duties []float64
		temps  map[string]float64
		action string
	}
	var samples []sample
	for i := 0; i < 800; i++ {
		if err := d.tick(ctx); err != nil {
			t.Fatal(err)
		}
		r, _ := be.Read(ctx)
		sd := append([]float64(nil), r.PWMDuties...)
		st := map[string]float64{}
		for k, v := range r.Temps {
			st[k] = v
		}
		d.statusMu.Lock()
		action := d.snap.action
		d.statusMu.Unlock()
		samples = append(samples, sample{sd, st, action})
		time.Sleep(20 * time.Millisecond)
	}

	tail := samples[len(samples)-100:]
	cpuMax := 0.0
	for _, s := range tail {
		if s.temps["cpu"] > cpuMax {
			cpuMax = s.temps["cpu"]
		}
	}
	if cpuMax >= 95 {
		t.Fatalf("tail cpu temp %f reached hard cap; regime not settled", cpuMax)
	}

	for g := 0; g < 5; g++ {
		lo, hi := 1e9, -1e9
		for _, s := range tail {
			if s.duties[g] < lo {
				lo = s.duties[g]
			}
			if s.duties[g] > hi {
				hi = s.duties[g]
			}
		}
		if hi-lo > 0.15 {
			t.Fatalf("group %d duty never settled: range %f..%f", g, lo, hi)
		}
	}

	if knots := len(prof.KnotsCopy()); knots < 2 {
		t.Fatalf("expected the learned regime committed as knots, got %d", knots)
	}

	cpuFinal := tail[len(tail)-1].duties[4]
	if cpuFinal <= 0.21 {
		t.Fatalf("cpu cooler duty %f never stepped up from the seed", cpuFinal)
	}
}
