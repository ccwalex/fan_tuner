package sensors

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/alexpy/fan_optimizer/internal/config"
)

func TestHwmonDirResolvesChipName(t *testing.T) {
	root := t.TempDir()
	old := hwmonRoot
	hwmonRoot = root
	t.Cleanup(func() { hwmonRoot = old })

	for _, d := range []struct{ dir, name string }{
		{"hwmon3", "coretemp"},
		{"hwmon4", "nct6687"},
	} {
		p := filepath.Join(root, d.dir)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "name"), []byte(d.name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("hwmonN passes through", func(t *testing.T) {
		if got, want := hwmonDir("hwmon4"), filepath.Join(root, "hwmon4"); got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	})
	t.Run("chip name resolves to its hwmon dir", func(t *testing.T) {
		if got, want := hwmonDir("nct6687"), filepath.Join(root, "hwmon4"); got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	})
	t.Run("unknown name falls back to class path", func(t *testing.T) {
		if got, want := hwmonDir("bogus"), filepath.Join(root, "bogus"); got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	})
}

// fan%d_input is the real sysfs RPM file; fan%d does not exist.
func TestReadUsesFanInput(t *testing.T) {
	root := t.TempDir()
	old := hwmonRoot
	hwmonRoot = root
	t.Cleanup(func() { hwmonRoot = old })

	chip := filepath.Join(root, "hwmon4")
	if err := os.MkdirAll(chip, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chip, "name"), []byte("nct6687\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chip, "pwm1"), []byte("128\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chip, "fan1_input"), []byte("1110\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	l := &Linux{Groups: config.GroupsConfig{Groups: []config.GroupPWM{{
		Name:     "cpu_cooler",
		Channels: []config.PWMChan{{Hwmon: "nct6687", PWM: 1}},
	}}}}
	l.Groups.Defaults()

	r, err := l.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.RPMs[0], 1110.0; got != want {
		t.Fatalf("rpm got %v want %v", got, want)
	}
	if got, want := r.PWMDuties[0], 128.0/255.0; got != want {
		t.Fatalf("duty got %v want %v", got, want)
	}
}

func TestUnderTarget(t *testing.T) {
	targets := config.TempTargets{CPU: 75, GPU0: 78, GPU1: 0}
	t.Run("all below margin", func(t *testing.T) {
		temps := map[string]float64{"cpu": 70, "gpu0": 73}
		if !UnderTarget(temps, targets, 0, 5) {
			t.Fatal("expected under")
		}
	})
	t.Run("one at margin boundary", func(t *testing.T) {
		temps := map[string]float64{"cpu": 70, "gpu0": 74}
		if UnderTarget(temps, targets, 0, 5) {
			t.Fatal("73 margin needs <=73; 74 is not under")
		}
	})
	t.Run("offset shrinks effective target", func(t *testing.T) {
		temps := map[string]float64{"cpu": 68, "gpu0": 71}
		if !UnderTarget(temps, targets, 2, 5) {
			t.Fatal("expected under with offset")
		}
	})
	t.Run("missing sensor", func(t *testing.T) {
		temps := map[string]float64{"cpu": 60}
		if UnderTarget(temps, targets, 0, 5) {
			t.Fatal("gpu0 required")
		}
	})
	t.Run("zero margin", func(t *testing.T) {
		temps := map[string]float64{"cpu": 50, "gpu0": 50}
		if UnderTarget(temps, targets, 0, 0) {
			t.Fatal("margin 0 disables under")
		}
	})
	t.Run("ignores zero target gpu1", func(t *testing.T) {
		temps := map[string]float64{"cpu": 70, "gpu0": 73}
		if !UnderTarget(temps, targets, 0, 5) {
			t.Fatal("gpu1 target 0 should be ignored")
		}
	})
}