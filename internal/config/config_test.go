package config

import "testing"

func TestDefaultsCommitThresholds(t *testing.T) {
	g := GroupsConfig{}
	g.Defaults()
	if g.CommitPWMThresh != 0.10 {
		t.Fatalf("over thresh: %v", g.CommitPWMThresh)
	}
	if g.CommitPWMThreshUnder != 0.05 {
		t.Fatalf("under thresh: %v", g.CommitPWMThreshUnder)
	}
}

func TestClampGroupDuty(t *testing.T) {
	g := GroupsConfig{Groups: []GroupPWM{
		{Name: "a", MinPWM: 0.25},
		{Name: "b"},
	}}
	g.Defaults()
	if d := g.ClampGroupDuty(0, 0.1); d != 0.25 {
		t.Fatalf("floor: got %v want 0.25", d)
	}
	if d := g.ClampGroupDuty(0, 0.5); d != 0.5 {
		t.Fatalf("above floor: got %v", d)
	}
	if d := g.ClampGroupDuty(1, 0); d != 0 {
		t.Fatalf("no floor: got %v", d)
	}
}

func TestMergeTargetsRaises(t *testing.T) {
	g := GroupsConfig{
		TempTargetsC: TempTargets{CPU: 75, GPU0: 78, GPU1: 78},
		TempHardCapC: TempTargets{CPU: 95, GPU0: 83, GPU1: 83},
	}
	// zero fields mean "unchanged"
	if err := g.MergeTargets(TempTargets{CPU: 80}, TempTargets{}); err != nil {
		t.Fatal(err)
	}
	if g.TempTargetsC.CPU != 80 || g.TempTargetsC.GPU0 != 78 {
		t.Fatalf("targets: %+v", g.TempTargetsC)
	}
	if g.TempHardCapC.GPU0 != 83 {
		t.Fatalf("hard cap should be untouched: %+v", g.TempHardCapC)
	}
}

func TestMergeTargetsRejectsTargetAtOrAboveCap(t *testing.T) {
	g := GroupsConfig{
		TempTargetsC: TempTargets{CPU: 75, GPU0: 78, GPU1: 78},
		TempHardCapC: TempTargets{CPU: 95, GPU0: 83, GPU1: 83},
	}
	if err := g.MergeTargets(TempTargets{GPU0: 83}, TempTargets{}); err == nil {
		t.Fatal("target at hard cap must be rejected")
	}
	if err := g.MergeTargets(TempTargets{GPU0: 90}, TempTargets{}); err == nil {
		t.Fatal("target above hard cap must be rejected")
	}
	if g.TempTargetsC.GPU0 != 78 {
		t.Fatalf("rejected merge must not mutate: %+v", g.TempTargetsC)
	}
}

func TestMergeTargetsRaisesCapWithTarget(t *testing.T) {
	g := GroupsConfig{
		TempTargetsC: TempTargets{CPU: 75, GPU0: 78, GPU1: 78},
		TempHardCapC: TempTargets{CPU: 95, GPU0: 83, GPU1: 83},
	}
	// Raising target to 85 requires raising the cap in the same call.
	if err := g.MergeTargets(TempTargets{GPU0: 85}, TempTargets{GPU0: 90}); err != nil {
		t.Fatal(err)
	}
	if g.TempTargetsC.GPU0 != 85 || g.TempHardCapC.GPU0 != 90 {
		t.Fatalf("both should move: %+v %+v", g.TempTargetsC, g.TempHardCapC)
	}
}

func TestMergeTargetsRejectsOutOfRange(t *testing.T) {
	g := GroupsConfig{TempTargetsC: TempTargets{CPU: 75}, TempHardCapC: TempTargets{CPU: 95}}
	if err := g.MergeTargets(TempTargets{CPU: 5}, TempTargets{}); err == nil {
		t.Fatal("absurdly low target must be rejected")
	}
	if err := g.MergeTargets(TempTargets{CPU: 200}, TempTargets{}); err == nil {
		t.Fatal("absurdly high target must be rejected")
	}
}

func TestMergeGroupMinPWM(t *testing.T) {
	g := GroupsConfig{Groups: []GroupPWM{
		{Name: "rear_a", MinPWM: 0, Channels: []PWMChan{{Hwmon: "hwmon2", PWM: 1}}},
		{Name: "cpu_cooler", Channels: []PWMChan{{Hwmon: "hwmon3", PWM: 1}}},
	}}
	if err := g.MergeGroupMinPWM([]GroupPWM{
		{Name: "rear_a", MinPWM: 0.15},
		{Name: "cpu_cooler", MinPWM: 0.3},
	}); err != nil {
		t.Fatal(err)
	}
	if g.Groups[0].MinPWM != 0.15 || g.Groups[1].MinPWM != 0.3 {
		t.Fatalf("merge: %+v", g.Groups)
	}
	if g.Groups[0].Channels[0].Hwmon != "hwmon2" {
		t.Fatal("channels must be preserved")
	}
	if err := g.MergeGroupMinPWM([]GroupPWM{{Name: "nope", MinPWM: 0.1}}); err == nil {
		t.Fatal("expected unknown group error")
	}
}