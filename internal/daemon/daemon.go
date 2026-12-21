package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/alexpy/fan_optimizer/internal/config"
	"github.com/alexpy/fan_optimizer/internal/feedback"
	"github.com/alexpy/fan_optimizer/internal/gpucurve"
	"github.com/alexpy/fan_optimizer/internal/observe"
	"github.com/alexpy/fan_optimizer/internal/profile"
	"github.com/alexpy/fan_optimizer/internal/search"
	"github.com/alexpy/fan_optimizer/internal/sensors"
)

// Daemon runs the 0.5Hz control loop.
type Daemon struct {
	Groups   config.GroupsConfig
	GPU      config.GPUCurveConfig
	Prof     *profile.Profile
	Feedback *feedback.Store
	Backend  sensors.Backend
	GPUCtl   *gpucurve.Controller

	mu            sync.Mutex
	emaX          profile.LoadContext
	stableSince   time.Time
	stableAnchor  profile.LoadContext
	search        *search.State
	trialStart    time.Time
	uApply        []float64
	uRef          []float64
	liveTweak     []float64
	inTrial       bool
	lastUnderAt   time.Time
	obsPath       string
	seedDone      bool
	socketPath    string
	startedAt     time.Time

	// statusMu guards snap only; the control loop stays lock-free and
	// publishes what it is doing for `fanctl status` / the web UI.
	statusMu sync.Mutex
	snap     statusSnap
}

// statusSnap is the last published control-loop state (guarded by statusMu).
type statusSnap struct {
	action    string
	inTrial   bool
	seeded    bool
	trialMode search.TrialMode
	temps     map[string]float64
	duties    []float64
	ambient   float64
	load      profile.LoadContext
	tickAt    time.Time
	targets   config.TempTargets
	hardCap   config.TempTargets
	names     []string
	minPWM    []float64
}

// New constructs daemon.
func New(g config.GroupsConfig, gpu config.GPUCurveConfig, prof *profile.Profile, fb *feedback.Store, be sensors.Backend) *Daemon {
	n := be.GroupCount()
	return &Daemon{
		Groups: g, GPU: gpu, Prof: prof, Feedback: fb, Backend: be,
		GPUCtl:   gpucurve.New(gpu, 2),
		uApply:   make([]float64, n),
		uRef:     make([]float64, n),
		obsPath:  filepath.Join(g.DataDir, "observations.jsonl"),
		socketPath: g.SocketPath,
		startedAt:  time.Now(),
		snap:       statusSnap{action: "starting"},
	}
}

// Run until context cancelled.
func (d *Daemon) Run(ctx context.Context) error {
	runtime.GOMAXPROCS(1)
	interval := time.Duration(float64(time.Second) / d.Groups.TickHz)
	if interval < time.Second {
		interval = 2 * time.Second
	}
	go d.serveSocket(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = d.Backend.ReleaseControl()
			return nil
		case <-ticker.C:
			if err := d.tick(ctx); err != nil {
				_ = err
			}
		}
	}
}

func (d *Daemon) tick(ctx context.Context) error {
	read, err := d.Backend.Read(ctx)
	if err != nil {
		return err
	}
	d.recordTick(read)
	targets, hardCap, underMargin := d.targetsSnapshot()
	x := sensors.ContextFromReading(read, d.Groups.TDPWatts)
	d.updateEMA(x)
	x = d.emaX

	human, loud, hot := d.Feedback.Snapshot()
	if loud || hot {
		d.Feedback.ClearFlags()
	}

	mode := d.Prof.Mode()
	n := d.Backend.GroupCount()

	if mode == "observe" {
		uBios := observe.BiosSeed(read.PWMDuties)
		if len(uBios) == 0 {
			uBios = make([]float64, n)
			for i := range uBios {
				uBios[i] = 0.3
			}
		}
		k := observe.FirstKnot(x, read.TAmb, uBios)
		d.Prof.AppendKnot(k)
		_ = d.Prof.Save()
		d.Prof.SetMode("control")
		copy(d.uRef, k.U0)
		copy(d.uApply, k.U0)
		under := sensors.UnderTarget(read.Temps, targets, human.TempTargetOffsetC, underMargin)
		mode := search.PickTrialMode(false, false, under)
		d.search = search.NewState(d.uRef, human.SearchAggression, time.Now().UnixNano(), mode, d.minPWMSlice(n))
		d.inTrial = true
		d.trialStart = time.Now()
		d.search.Active = true
		d.publishTrial()
		return nil
	}

	// hard cap
	if sensors.OverHardCap(read.Temps, hardCap) {
		d.setAction("hard cap hit — fans at 100%")
		for i := 0; i < n; i++ {
			_ = d.writeGroupDuty(i, 1)
		}
		return nil
	}

	uInterp, ok := d.Prof.NearestURef(x, read.TAmb, n)
	if !ok || len(uInterp) < n {
		uInterp = append([]float64(nil), d.uRef...)
	}

	gpuTemps := []float64{
		read.Temps["gpu0"],
		read.Temps["gpu1"],
	}
	dt := 1.0 / d.Groups.TickHz
	if duties := d.GPUCtl.Tick(gpuTemps, dt); duties != nil {
		for i, pct := range duties {
			_ = d.Backend.WriteGPUFan(i, pct)
		}
	}

	stable := d.loadStable(x)
	miss := sensors.MissTarget(read.Temps, targets, human.TempTargetOffsetC)
	under := sensors.UnderTarget(read.Temps, targets, human.TempTargetOffsetC, underMargin)
	settleDur := time.Duration(d.Groups.SettleSec * float64(time.Second))
	underCooldown := time.Since(d.lastUnderAt) >= settleDur
	newCell := d.farFromKnots(x, read.TAmb)
	ambientDrift := d.ambientDrift(x, read.TAmb)
	// Prefer under-target step-down whenever temps have margin. Do not start
	// mixed explore while under-cooled (newCell/ambientDrift used to force
	// TrialExplore and blocked under trials). During under cooldown, skip
	// newCell/ambient searches so PWM is not yanked back toward the old knot.
	underReady := under && underCooldown
	needSearch := d.inTrial || !d.seedDone ||
		(stable && (miss || hot || underReady || loud ||
			(!under && (newCell || ambientDrift))))

	if needSearch && stable && d.search == nil {
		base := uInterp
		if miss && len(d.uRef) == n {
			base = d.uRef
		}
		mode := search.PickTrialMode(miss, hot, underReady)
		d.search = search.NewState(base, human.SearchAggression, time.Now().UnixNano(), mode, d.minPWMSlice(n))
		d.inTrial = true
		d.trialStart = time.Now()
		d.publishTrial()
	}

	if d.inTrial && d.search != nil && stable {
		if d.search.Mode == search.TrialUnder && miss {
			d.inTrial = false
			d.search = nil
			d.lastUnderAt = time.Now()
			d.publishTrial()
		} else {
			d.setAction("trial: " + trialModeName(d.search.Mode))
			over := miss || hot
			candidate := d.search.SuggestTrial()
			for i := 0; i < n; i++ {
				candidate[i] = d.clampGroupDuty(i, candidate[i])
				_ = d.writeGroupDuty(i, candidate[i])
			}
			d.uApply = candidate
			if time.Since(d.trialStart) >= settleDur {
				o := profile.Observation{
					X: x, TAmb: read.TAmb, U: candidate, Temps: read.Temps,
					RPMSum: d.rpmSum(read), Trial: true,
				}
				_ = sensors.AppendObs(d.obsPath, o)
				os, _ := search.Score(read.Temps, targets, read.TAmb, human.NoiseWeight, o.RPMSum, human.SearchAggression)
				uRef := d.cellRef(x, read.TAmb, uInterp)
				commit := false
				switch d.search.Mode {
				case search.TrialUnder:
					commit = search.ShouldCommitUnder(uRef, candidate, d.Groups.CommitPWMThreshUnder, os, miss)
					d.lastUnderAt = time.Now()
				default:
					commit = search.ShouldCommit(uRef, candidate, d.Groups.CommitPWMThresh) && (os == 0 || !over)
				}
				if commit {
					k := profile.Knot{X: x, TAmb: read.TAmb, U: append([]float64(nil), candidate...), U0: append([]float64(nil), uRef...)}
					d.Prof.AppendKnot(k)
					_ = d.Prof.Save()
					copy(d.uRef, candidate)
				}
				d.inTrial = false
				d.search = nil
				d.seedDone = true
				d.publishTrial()
			}
			return nil
		}
	}

	// exploit: interpolate + slew
	d.setAction("control: interpolating from learned knots")
	target := uInterp
	if len(d.liveTweak) == n {
		target = d.liveTweak
	}
	for i := 0; i < n; i++ {
		d.uApply[i] = slew(d.uApply[i], target[i], 0.08)
		d.uApply[i] = d.clampGroupDuty(i, d.uApply[i])
		_ = d.writeGroupDuty(i, d.uApply[i])
	}
	return nil
}

func (d *Daemon) minPWMSlice(n int) []float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Groups.MinPWMSlice(n)
}

// targetsSnapshot returns targets, hard caps, and undercool margin under lock.
func (d *Daemon) targetsSnapshot() (config.TempTargets, config.TempTargets, float64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Groups.TempTargetsC, d.Groups.TempHardCapC, d.Groups.UndercoolMarginC
}

func (d *Daemon) clampGroupDuty(group int, duty float64) float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.Groups.ClampGroupDuty(group, duty)
}

func (d *Daemon) writeGroupDuty(group int, duty float64) error {
	err := d.Backend.WriteGroupDuty(group, duty)
	// Reflect the commanded duty in status immediately; the next tick's read
	// replaces it with the value the hardware actually reports.
	d.publish(func(s *statusSnap) {
		if group >= 0 && group < len(s.duties) {
			s.duties[group] = duty
		}
	})
	return err
}

func (d *Daemon) setBackendGroups(g config.GroupsConfig) {
	g.Defaults()
	if lg, ok := d.Backend.(*sensors.Linux); ok {
		lg.SetGroups(g)
	}
	if sb, ok := d.Backend.(*sensors.SimBackend); ok {
		sb.SetGroups(g)
	}
}

func slew(cur, tgt, step float64) float64 {
	if tgt-cur > step {
		return cur + step
	}
	if cur-tgt > step {
		return cur - step
	}
	return tgt
}

func (d *Daemon) updateEMA(x profile.LoadContext) {
	const a = 0.35
	d.emaX.CPU = a*x.CPU + (1-a)*d.emaX.CPU
	d.emaX.GPU0 = a*x.GPU0 + (1-a)*d.emaX.GPU0
	d.emaX.GPU1 = a*x.GPU1 + (1-a)*d.emaX.GPU1
}

func (d *Daemon) loadStable(x profile.LoadContext) bool {
	dist := math.Sqrt((x.CPU-d.stableAnchor.CPU)*(x.CPU-d.stableAnchor.CPU) +
		(x.GPU0-d.stableAnchor.GPU0)*(x.GPU0-d.stableAnchor.GPU0) +
		(x.GPU1-d.stableAnchor.GPU1)*(x.GPU1-d.stableAnchor.GPU1))
	if dist > 0.08 {
		d.stableAnchor = x
		d.stableSince = time.Now()
		return false
	}
	return time.Since(d.stableSince) >= time.Duration(d.Groups.StableSec*float64(time.Second))
}

func (d *Daemon) farFromKnots(x profile.LoadContext, tAmb float64) bool {
	knots := d.Prof.KnotsCopy()
	if len(knots) == 0 {
		return true
	}
	minD := 1e9
	for _, k := range knots {
		dd := profile.LoadContext{
			CPU: math.Abs(x.CPU-k.X.CPU), GPU0: math.Abs(x.GPU0-k.X.GPU0), GPU1: math.Abs(x.GPU1-k.X.GPU1),
		}
		dist := math.Sqrt(dd.CPU*dd.CPU + dd.GPU0*dd.GPU0 + dd.GPU1*dd.GPU1)
		if math.Abs(tAmb-k.TAmb) > d.Groups.AmbientStepC {
			dist += d.Groups.LoadStep
		}
		if dist < minD {
			minD = dist
		}
	}
	return minD > d.Groups.LoadStep
}

func (d *Daemon) ambientDrift(x profile.LoadContext, tAmb float64) bool {
	knots := d.Prof.KnotsCopy()
	for _, k := range knots {
		if math.Abs(x.CPU-k.X.CPU) < 0.1 && math.Abs(x.GPU0-k.X.GPU0) < 0.1 && math.Abs(x.GPU1-k.X.GPU1) < 0.1 {
			return math.Abs(tAmb-k.TAmb) >= d.Groups.AmbientStepC
		}
	}
	return false
}

func (d *Daemon) cellRef(x profile.LoadContext, tAmb float64, fallback []float64) []float64 {
	best := fallback
	bestD := 1e9
	for _, k := range d.Prof.KnotsCopy() {
		d := math.Abs(k.X.CPU-x.CPU) + math.Abs(k.X.GPU0-x.GPU0) + math.Abs(k.X.GPU1-x.GPU1) + math.Abs(k.TAmb-tAmb)*0.05
		if d < bestD {
			bestD = d
			best = k.U
		}
	}
	return append([]float64(nil), best...)
}

func (d *Daemon) rpmSum(r sensors.Reading) float64 {
	s := 0.0
	for _, v := range r.RPMs {
		s += v
	}
	return s
}

func (d *Daemon) serveSocket(ctx context.Context) {
	_ = os.Remove(d.socketPath)
	ln, err := net.Listen("unix", d.socketPath)
	if err != nil {
		return
	}
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
				continue
			}
		}
		go d.handleConn(conn)
	}
}

func (d *Daemon) handleConn(c net.Conn) {
	defer c.Close()
	buf := make([]byte, 4096)
	n, err := c.Read(buf)
	if err != nil || n == 0 {
		return
	}
	var msg map[string]string
	if err := json.Unmarshal(buf[:n], &msg); err != nil {
		return
	}
	switch msg["cmd"] {
	case "too-loud":
		d.Feedback.TooLoudEvent()
	case "too-hot":
		d.Feedback.TooHotEvent()
	case "observe":
		d.Prof.SetMode("observe")
		d.seedDone = false
		d.setAction("observe (seeding from BIOS PWM)")
		d.publishTrial()
	case "seed-done":
		d.seedDone = true
		d.publishTrial()
	case "status":
		// handled after switch; reply carries the document
	case "set-targets":
		targets := config.TempTargets{
			CPU:  atof(msg["cpu"]),
			GPU0: atof(msg["gpu0"]),
			GPU1: atof(msg["gpu1"]),
		}
		hard := config.TempTargets{
			CPU:  atof(msg["cpu_hard"]),
			GPU0: atof(msg["gpu0_hard"]),
			GPU1: atof(msg["gpu1_hard"]),
		}
		if err := d.ApplyTargets(targets, hard); err != nil {
			_, _ = c.Write([]byte(`{"ok":false,"error":"` + err.Error() + `"}`))
			return
		}
	case "reload-gpu":
		if p := msg["path"]; p != "" {
			var gc config.GPUCurveConfig
			if config.LoadJSON(p, &gc) == nil {
				d.GPU = gc
				d.GPUCtl = gpucurve.New(gc, 2)
				d.Prof.CurveGen++
				_ = d.Prof.Save()
			}
		}
	case "reload-groups":
		if p := msg["path"]; p != "" {
			var gc config.GroupsConfig
			if config.LoadJSON(p, &gc) == nil {
				gc.Defaults()
				d.ApplyGroupsMinPWM(gc)
				d.ApplyTargets(gc.TempTargetsC, gc.TempHardCapC)
			}
		}
	default:
		if msg["cmd"] == "sim-load" {
			if sb, ok := d.Backend.(*sensors.SimBackend); ok {
				cpu := atof(msg["cpu"])
				g0 := atof(msg["gpu0"])
				g1 := atof(msg["gpu1"])
				sb.SetSimLoad(cpu, g0, g1)
			}
		}
	}
	if msg["cmd"] == "status" {
		_, _ = c.Write([]byte(d.Status()))
		return
	}
	_, _ = c.Write([]byte(`{"ok":true}`))
}

// ApplyTargets updates live temp targets / hard caps (zero = unchanged).
func (d *Daemon) ApplyTargets(targets, hard config.TempTargets) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.Groups.MergeTargets(targets, hard); err != nil {
		return err
	}
	return nil
}

// ApplyGroupsMinPWM reloads full groups file but only applies min_pwm fields in-process.
func (d *Daemon) ApplyGroupsMinPWM(fromDisk config.GroupsConfig) {
	d.mu.Lock()
	for i := range d.Groups.Groups {
		if i < len(fromDisk.Groups) && d.Groups.Groups[i].Name == fromDisk.Groups[i].Name {
			d.Groups.Groups[i].MinPWM = fromDisk.Groups[i].MinPWM
		} else {
			for _, fg := range fromDisk.Groups {
				if fg.Name == d.Groups.Groups[i].Name {
					d.Groups.Groups[i].MinPWM = fg.MinPWM
					break
				}
			}
		}
	}
	d.Groups.Defaults()
	g := d.Groups
	d.mu.Unlock()
	d.setBackendGroups(g)
}

// ApplyGPUCurve updates in-process GPU controller (from web UI).
func (d *Daemon) ApplyGPUCurve(gc config.GPUCurveConfig) {
	d.GPU = gc
	n := len(gc.GPUs)
	if n == 0 {
		n = 2
	}
	d.GPUCtl = gpucurve.New(gc, n)
	d.Prof.CurveGen++
	_ = d.Prof.Save()
}

// SetCurveGen bumps profile generation on human GPU retune.
func (d *Daemon) SetCurveGen(gen int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Prof.CurveGen = gen
	_ = d.Prof.Save()
}

// Status JSON for fanctl status.
func (d *Daemon) Status() string {
	d.mu.Lock()
	targets, hardCap, names, minPWM := d.Groups.TempTargetsC, d.Groups.TempHardCapC, make([]string, len(d.Groups.Groups)), d.Groups.MinPWMSlice(len(d.Groups.Groups))
	for i := range d.Groups.Groups {
		names[i] = d.Groups.Groups[i].Name
	}
	d.mu.Unlock()

	d.statusMu.Lock()
	s := d.snap
	s.temps = copyTemps(s.temps)
	s.duties = append([]float64(nil), s.duties...)
	d.statusMu.Unlock()

	doc := map[string]any{
		"mode":       d.Prof.Mode(),
		"knots":      len(d.Prof.KnotsCopy()),
		"in_trial":   s.inTrial && !strings.HasPrefix(s.action, "hard cap"),
		"seeded":     s.seeded,
		"uptime_sec": int(time.Since(d.startedAt).Seconds()),
		"action":     s.action,
		"targets_c": map[string]float64{
			"cpu": targets.CPU, "gpu0": targets.GPU0, "gpu1": targets.GPU1,
		},
		"hard_cap_c": map[string]float64{
			"cpu": hardCap.CPU, "gpu0": hardCap.GPU0, "gpu1": hardCap.GPU1,
		},
	}
	if len(s.duties) > 0 {
		groups := make([]map[string]any, 0, len(s.duties))
		for i, duty := range s.duties {
			g := map[string]any{"duty_pct": round1(duty * 100)}
			if i < len(names) {
				g["name"] = names[i]
				if i < len(minPWM) {
					g["min_pwm_pct"] = round1(minPWM[i] * 100)
				}
			}
			groups = append(groups, g)
		}
		doc["groups"] = groups
	}
	if len(s.temps) > 0 {
		doc["temps_c"] = s.temps
		doc["ambient_c"] = round1(s.ambient)
		doc["load_frac"] = map[string]float64{
			"cpu":  round2(s.load.CPU),
			"gpu0": round2(s.load.GPU0),
			"gpu1": round2(s.load.GPU1),
		}
		doc["tick_age_sec"] = round1(time.Since(s.tickAt).Seconds())
	}
	if s.trialMode >= 0 && s.inTrial && !strings.HasPrefix(s.action, "hard cap") {
		doc["trial_mode"] = trialModeName(s.trialMode)
	}
	human, _, _ := d.Feedback.Snapshot()
	doc["human"] = map[string]float64{
		"noise_weight":         round2(human.NoiseWeight),
		"search_aggression":    round2(human.SearchAggression),
		"temp_target_offset_c": round1(human.TempTargetOffsetC),
	}
	b, _ := json.MarshalIndent(doc, "", "  ")
	return string(b)
}

// publish records control-loop state for status queries.
func (d *Daemon) publish(mut func(*statusSnap)) {
	d.statusMu.Lock()
	mut(&d.snap)
	d.statusMu.Unlock()
}

// recordTick stores the latest sensor snapshot for status queries.
func (d *Daemon) recordTick(r sensors.Reading) {
	temps := make(map[string]float64, len(r.Temps))
	for k, v := range r.Temps {
		temps[k] = round1(v)
	}
	duties := append([]float64(nil), r.PWMDuties...)
	d.publish(func(s *statusSnap) {
		s.temps = temps
		s.duties = duties
		s.ambient = r.TAmb
		s.load = d.emaX
		s.tickAt = time.Now()
	})
}

// setAction labels what the control loop is doing, for status output.
func (d *Daemon) setAction(action string) {
	d.publish(func(s *statusSnap) { s.action = action })
}

// publishTrial records trial state for status queries.
func (d *Daemon) publishTrial() {
	mode := search.TrialMode(-1)
	if d.search != nil {
		mode = d.search.Mode
	}
	inTrial, seeded := d.inTrial, d.seedDone
	d.publish(func(s *statusSnap) {
		s.inTrial = inTrial
		s.seeded = seeded
		s.trialMode = mode
	})
}

func copyTemps(m map[string]float64) map[string]float64 {
	if m == nil {
		return nil
	}
	out := make(map[string]float64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func trialModeName(m search.TrialMode) string {
	switch m {
	case search.TrialOver:
		return "over (stepping PWM up)"
	case search.TrialUnder:
		return "under (stepping PWM down)"
	default:
		return "explore (differential split)"
	}
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }
func round2(v float64) float64 { return math.Round(v*100) / 100 }

// ErrHelp for CLI.
var ErrHelp = fmt.Errorf("see -h")

func atof(s string) float64 {
	var f float64
	_, _ = fmt.Sscan(s, &f)
	return f
}