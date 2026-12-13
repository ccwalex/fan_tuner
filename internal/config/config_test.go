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