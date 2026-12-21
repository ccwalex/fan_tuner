// Package config holds JSON-serializable configuration (stdlib only).
package config

import (
	"encoding/json"
	"fmt"
	"os"
)

// GroupPWM maps one logical fan group to hwmon PWM channels.
type GroupPWM struct {
	Name     string    `json:"name"`
	MinPWM   float64   `json:"min_pwm,omitempty"` // 0..1 duty floor; 0 = none
	Channels []PWMChan `json:"channels"`
}

// PWMChan is a sysfs pwm path fragment: hwmon name + pwm index (1-based).
type PWMChan struct {
	Hwmon string `json:"hwmon"` // e.g. "hwmon2"
	PWM   int    `json:"pwm"`   // 1..n
}

// GroupsConfig defines case/CPU bundles and thermal targets.
type GroupsConfig struct {
	Groups          []GroupPWM         `json:"groups"`
	TDPWatts        TDPLimits          `json:"tdp_watts"`
	TempTargetsC    TempTargets        `json:"temp_targets_c"`
	TempHardCapC    TempTargets        `json:"temp_hard_cap_c"`
	CommitPWMThresh      float64 `json:"commit_pwm_threshold"`       // default 0.10
	CommitPWMThreshUnder float64 `json:"commit_pwm_threshold_under"` // default 0.05; under-target commits only
	LoadStep             float64 `json:"load_step"`                  // power frac step
	AmbientStepC    float64            `json:"ambient_step_c"`
	StableSec       float64            `json:"stable_sec"`
	SettleSec       float64            `json:"settle_sec"`
	TickHz          float64            `json:"tick_hz"`
	SocketPath         string             `json:"socket_path"`
	DataDir            string             `json:"data_dir"`
	UndercoolMarginC   float64            `json:"undercool_margin_c"` // default 5: step-down when all temps this far below target
}

// TDPLimits for normalizing power context.
type TDPLimits struct {
	CPU  float64 `json:"cpu"`
	GPU0 float64 `json:"gpu0"`
	GPU1 float64 `json:"gpu1"`
}

// TempTargets per sensor name: cpu, gpu0, gpu1.
type TempTargets struct {
	CPU  float64 `json:"cpu"`
	GPU0 float64 `json:"gpu0"`
	GPU1 float64 `json:"gpu1"`
}

// HumanConfig loudness vs aggressiveness from feedback.
type HumanConfig struct {
	NoiseWeight       float64 `json:"noise_weight"`
	SearchAggression  float64 `json:"search_aggression"` // 1 = default
	TempTargetOffsetC float64 `json:"temp_target_offset_c"`
}

// GPUCurveConfig per-GPU human curve (not learned).
type GPUCurveConfig struct {
	Mode      string      `json:"mode"` // "nvidia-auto" | "curve"
	GPUs      []GPUParams `json:"gpus"`
	TCritC    float64     `json:"t_crit_c"`
}

// GPUParams human knobs.
type GPUParams struct {
	Index      int     `json:"index"`
	TOn        float64 `json:"t_on"`
	TOff       float64 `json:"t_off"`
	MinDuty    float64 `json:"min_duty"`
	TFull      float64 `json:"t_full"`
	Scale      float64 `json:"scale"`
	SlewUp     float64 `json:"slew_up"`
	SlewDown   float64 `json:"slew_down"`
	CurveGen   int     `json:"curve_gen"` // bumps on human retune
}

// LoadJSON reads a JSON file into v.
func LoadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// SaveJSON writes v as indented JSON.
func SaveJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0644)
}

// Defaults fills zero fields on GroupsConfig.
func (g *GroupsConfig) Defaults() {
	if g.CommitPWMThresh == 0 {
		g.CommitPWMThresh = 0.10
	}
	if g.CommitPWMThreshUnder == 0 {
		g.CommitPWMThreshUnder = 0.05
	}
	if g.LoadStep == 0 {
		g.LoadStep = 0.15
	}
	if g.AmbientStepC == 0 {
		g.AmbientStepC = 4
	}
	if g.StableSec == 0 {
		g.StableSec = 8
	}
	if g.SettleSec == 0 {
		g.SettleSec = 45
	}
	if g.TickHz == 0 {
		g.TickHz = 0.5
	}
	if g.SocketPath == "" {
		g.SocketPath = "/run/fan-daemon.sock"
	}
	if g.DataDir == "" {
		g.DataDir = "data"
	}
	if g.TDPWatts.CPU == 0 {
		g.TDPWatts.CPU = 250
	}
	if g.TDPWatts.GPU0 == 0 {
		g.TDPWatts.GPU0 = 450
	}
	if g.TDPWatts.GPU1 == 0 {
		g.TDPWatts.GPU1 = 450
	}
	if g.UndercoolMarginC == 0 {
		g.UndercoolMarginC = 5
	}
	for i := range g.Groups {
		g.Groups[i].MinPWM = clampDuty(g.Groups[i].MinPWM)
	}
}

// MinPWM returns the configured floor for group i (0..1).
func (g *GroupsConfig) MinPWM(i int) float64 {
	if i < 0 || i >= len(g.Groups) {
		return 0
	}
	return g.Groups[i].MinPWM
}

// ClampGroupDuty applies group min_pwm and caps at 1.
func (g *GroupsConfig) ClampGroupDuty(group int, duty float64) float64 {
	duty = clampDuty(duty)
	if m := g.MinPWM(group); duty < m {
		return m
	}
	return duty
}

// MinPWMSlice returns per-group floors for n groups.
func (g *GroupsConfig) MinPWMSlice(n int) []float64 {
	out := make([]float64, n)
	for i := 0; i < n && i < len(g.Groups); i++ {
		out[i] = g.Groups[i].MinPWM
	}
	return out
}

// MergeTargets applies nonzero temp targets / hard caps from src (other fields unchanged).
// A zero field means "leave unchanged" so callers can patch one sensor at a time.
func (g *GroupsConfig) MergeTargets(src, hard TempTargets) error {
	merged := g.TempTargetsC
	mergedHard := g.TempHardCapC
	patch := func(dst *float64, v float64, name string) error {
		if v == 0 {
			return nil
		}
		if v < minTargetC || v > maxTargetC {
			return fmt.Errorf("%s target %.1f°C out of range (%.0f..%.0f)", name, v, minTargetC, maxTargetC)
		}
		*dst = v
		return nil
	}
	for _, f := range []struct {
		dst  *float64
		v    float64
		name string
	}{
		{&merged.CPU, src.CPU, "cpu"},
		{&merged.GPU0, src.GPU0, "gpu0"},
		{&merged.GPU1, src.GPU1, "gpu1"},
	} {
		if err := patch(f.dst, f.v, f.name); err != nil {
			return err
		}
	}
	for _, f := range []struct {
		dst  *float64
		v    float64
		name string
	}{
		{&mergedHard.CPU, hard.CPU, "cpu"},
		{&mergedHard.GPU0, hard.GPU0, "gpu0"},
		{&mergedHard.GPU1, hard.GPU1, "gpu1"},
	} {
		if err := patch(f.dst, f.v, f.name); err != nil {
			return err
		}
	}
	if err := checkTargetBelowCap(merged, mergedHard); err != nil {
		return err
	}
	g.TempTargetsC = merged
	g.TempHardCapC = mergedHard
	return nil
}

const (
	minTargetC = 30.0
	maxTargetC = 110.0
)

// checkTargetBelowCap requires target < hard cap on every configured sensor.
func checkTargetBelowCap(t, cap TempTargets) error {
	for _, f := range []struct {
		target, cap float64
		name        string
	}{
		{t.CPU, cap.CPU, "cpu"},
		{t.GPU0, cap.GPU0, "gpu0"},
		{t.GPU1, cap.GPU1, "gpu1"},
	} {
		if f.target > 0 && f.cap > 0 && f.target >= f.cap {
			return fmt.Errorf("%s target %.1f°C must stay below hard cap %.1f°C", f.name, f.target, f.cap)
		}
	}
	return nil
}

// MergeGroupMinPWM updates min_pwm for groups named in updates (other fields unchanged).
func (g *GroupsConfig) MergeGroupMinPWM(updates []GroupPWM) error {
	byName := make(map[string]float64, len(updates))
	for _, u := range updates {
		byName[u.Name] = clampDuty(u.MinPWM)
	}
	for i := range g.Groups {
		if v, ok := byName[g.Groups[i].Name]; ok {
			g.Groups[i].MinPWM = v
			delete(byName, g.Groups[i].Name)
		}
	}
	if len(byName) > 0 {
		for name := range byName {
			return fmt.Errorf("unknown group %q", name)
		}
	}
	return nil
}

func clampDuty(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}