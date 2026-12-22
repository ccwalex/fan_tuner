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

var debugTrials = os.Getenv("FAN_DEBUG_TRIALS") != ""

// maxPhaseExtends bounds how many extra settle windows an under candidate
// may be observed for while its temps settle toward equilibrium.
const maxPhaseExtends = 3

// Daemon runs the 0.5Hz control loop.
type Daemon struct {
	Groups   config.GroupsConfig
	GPU      config.GPUCurveConfig
	Prof     *profile.Profile
	Feedback *feedback.Store
	Backend  sensors.Backend
	GPUCtl   *gpucurve.Controller

	mu             sync.Mutex
	emaX           profile.LoadContext
	stableSince    time.Time
	stableAnchor   profile.LoadContext
	search         *search.State
	trialStart     time.Time
	uApply         []float64
	uRef           []float64
	liveTweak      []float64
	inTrial        bool
	lastUnderAt    time.Time
	overFails      int       // consecutive over trials that failed to improve
	overDir        int       // over-trial step direction: +1 up, -1 down
	overHoldUntil  time.Time // converged-regime backoff: no over trials before
	underFails     int       // consecutive under probes that failed to settle
	underScale     float64   // shrink factor applied to underStep after failures
	underHoldUntil time.Time
	capHold        bool // stay at the cap vector until temps settle below it
	prevTemps      map[string]float64
	obsPath        string
	seedDone       bool
	socketPath     string
	startedAt      time.Time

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
		GPUCtl:     gpucurve.New(gpu, 2),
		uApply:     make([]float64, n),
		uRef:       make([]float64, n),
		overDir:    1,
		obsPath:    filepath.Join(g.DataDir, "observations.jsonl"),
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

	stable := d.loadStable(x)
	overCap := sensors.OverHardCap(read.Temps, hardCap)
	if !overCap && d.capHold {
		// Cap hysteresis: a single reading below the cap mid-transient is not
		// safe to resume control from — hold the full-speed vector until every
		// temp has settled below the cap with margin.
		if d.belowCapWithMargin(read.Temps, hardCap) && d.tempsSettled(read) {
			d.capHold = false
		} else {
			ones := make([]float64, n)
			for i := range ones {
				ones[i] = 1
			}
			copy(d.uApply, ones)
			d.applyCapVector(n)
			return nil
		}
	}
	if overCap {
		d.capHold = true
		ones := make([]float64, n)
		for i := range ones {
			ones[i] = 1
		}
		trialCap := d.inTrial && d.search != nil
		downCandCap := trialCap && d.search.Mode == search.TrialOver &&
			d.search.Phase == 1 && d.overDir < 0
		emergency := !trialCap || !downCandCap
		if trialCap {
			// The trial duty failed to hold the cap: discard it so no settle
			// evaluation can commit a vector that never produced the
			// observed temps.
			switch {
			case d.search.Mode == search.TrialUnder:
				d.lastUnderAt = time.Now()
			case downCandCap:
				// A quieter step tripped the cap: the incumbent level is the
				// best tested one. Hold it and back off.
				d.overDir = 1
				d.overFails = 0
				d.overHoldUntil = time.Now().Add(8 * d.settleDuration())
			default:
				d.overFails += 2
			}
			d.inTrial = false
			d.search = nil
			d.publishTrial()
		}
		if emergency && stable && profile.MaxPWMDelta(d.uRef, ones) > 0.05 {
			// The incumbent regime cannot hold the hard cap. Record full
			// speed as this cell's reference so control and interpolation
			// stay safe; the over-trial descent will re-test quieter levels
			// once temps allow.
			old := append([]float64(nil), d.uRef...)
			k := profile.Knot{X: x, TAmb: read.TAmb, U: append([]float64(nil), ones...), U0: old}
			d.Prof.AppendKnot(k)
			_ = d.Prof.Save()
			copy(d.uRef, ones)
			d.overDir = -1
			d.overFails = 0
			d.overHoldUntil = time.Time{}
		}
		copy(d.uApply, ones)
		d.setAction("hard cap hit — fans at 100%")
		d.applyCapVector(n)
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

	miss := sensors.MissTarget(read.Temps, targets, human.TempTargetOffsetC)
	under := sensors.UnderTarget(read.Temps, targets, human.TempTargetOffsetC, underMargin)
	settleDur := d.settleDuration()
	underCooldown := time.Since(d.lastUnderAt) >= settleDur
	newCell := d.farFromKnots(x, read.TAmb)
	ambientDrift := d.ambientDrift(x, read.TAmb)
	// A context change or a too-hot request re-opens over-target searching
	// even from a converged backoff, with fresh step escalation, and resets
	// the under-probe shrink factor.
	if (stable && (newCell || ambientDrift)) || hot {
		d.overDir = 1
		d.overFails = 0
		d.overHoldUntil = time.Time{}
		d.underFails = 0
		d.underScale = 0
		d.underHoldUntil = time.Time{}
	}
	// Prefer under-target step-down whenever temps have margin. Do not start
	// mixed explore while under-cooled (newCell/ambientDrift used to force
	// TrialExplore and blocked under trials). During under cooldown, skip
	// newCell/ambient searches so PWM is not yanked back toward the old knot.
	settled := d.tempsSettled(read)
	underReady := under && underCooldown && settled && !time.Now().Before(d.underHoldUntil)
	overReady := miss && !time.Now().Before(d.overHoldUntil)
	needSearch := d.inTrial || !d.seedDone ||
		(stable && settled && ((miss && overReady) || hot || underReady || loud ||
			(!under && (newCell || ambientDrift))))

	if needSearch && stable && d.search == nil {
		base := uInterp
		mode := search.TrialExplore
		switch {
		case miss || hot:
			mode = search.TrialOver
			// A/B against what is applied right now: after a hard-cap
			// excursion that is the only honest incumbent.
			if len(d.uApply) == n {
				base = append([]float64(nil), d.uApply...)
			} else if miss && len(d.uRef) == n {
				base = append([]float64(nil), d.uRef...)
			}
		case underReady:
			mode = search.TrialUnder
			// Step down from the cell's tested reference, not the IDW blend:
			// the blend pulls in higher-duty knots from neighboring cells, so
			// a quieter candidate could land above the commit reference and
			// be rejected by construction every cooldown cycle.
			if cr := d.cellRef(x, read.TAmb, uInterp); len(cr) == n {
				base = cr
			}
		}
		d.search = search.NewState(base, human.SearchAggression, time.Now().UnixNano(), mode, d.minPWMSlice(n))
		d.search.FailStreak = d.overFails
		d.search.Dir = d.overDir
		d.search.StepScale = d.underScale
		d.inTrial = true
		d.trialStart = time.Now()
		d.publishTrial()
	}

	if d.inTrial && d.search != nil {
		if !stable {
			// Hold the current trial duties; falling back to exploit here
			// would yank duties back to the knot mid-trial and corrupt the
			// settle measurement.
			d.setAction("trial: holding (load unsettled)")
			return nil
		}
		if d.search.Mode == search.TrialUnder && miss {
			d.inTrial = false
			d.search = nil
			d.lastUnderAt = time.Now()
			d.underProbeFailed()
			d.publishTrial()
		} else {
			s := d.search
			var duties []float64
			switch {
			case s.Mode == search.TrialOver && s.Phase == 0:
				// Base phase: hold the incumbent duty vector so the
				// candidate phase has a measured state to beat.
				duties = append([]float64(nil), s.URef...)
				d.setAction("trial: over (holding base)")
			case s.Mode == search.TrialUnder || s.Mode == search.TrialOver:
				duties = s.SuggestTrial()
				d.setAction("trial: " + trialModeName(s.Mode))
			default:
				duties = s.SuggestTrial()
				d.setAction("trial: " + trialModeName(s.Mode))
			}
			for i := 0; i < n; i++ {
				duties[i] = d.clampGroupDuty(i, duties[i])
				_ = d.writeGroupDuty(i, duties[i])
			}
			d.uApply = duties
			if time.Since(d.trialStart) >= settleDur {
				o := profile.Observation{
					X: x, TAmb: read.TAmb, U: duties, Temps: read.Temps,
					RPMSum: d.rpmSum(read), Trial: true,
				}
				_ = sensors.AppendObs(d.obsPath, o)
				os, _ := search.ScoreRaw(read.Temps, targets, human.NoiseWeight, o.RPMSum, human.SearchAggression)
				// Judge the candidate against the base this trial was
				// proposed from; recomputing cellRef here could measure
				// against a different knot if the nearest one moved.
				uRef := s.URef
				if s.Mode == search.TrialOver && s.Phase == 0 {
					// Base phase done: measure it, then test the candidate.
					s.BaseOS = os
					s.Phase = 1
					d.trialStart = time.Now()
					if debugTrials {
						fmt.Printf("DEBUG base done os=%.2f base=%.2v cpu=%.1f\n", os, duties, read.Temps["cpu"])
					}
					return nil
				}
				commit := false
				endTrial := true
				switch s.Mode {
				case search.TrialUnder:
					d.lastUnderAt = time.Now()
					moved := search.ShouldCommit(uRef, duties, d.Groups.CommitPWMThreshUnder)
					switch {
					case os > 0 || miss:
						// The step pushed temps past the comfort band:
						// too deep. Shrink the next probe.
						d.underProbeFailed()
					case !settled && s.Extends < maxPhaseExtends:
						// Temps are still moving toward the candidate's
						// equilibrium; keep observing before judging.
						s.Extends++
						d.trialStart = time.Now()
						endTrial = false
					case d.tempsRising(read):
						// Still climbing after the full observation budget:
						// the equilibrium sits deeper than this probe may
						// go. Treat as too deep and shrink.
						d.underProbeFailed()
					case !moved:
						// Stable, safe, but below the commit threshold:
						// this cell is at its quietest committable level.
						d.underConverged()
					default:
						commit = search.DutiesNotAboveRef(uRef, duties)
						if commit {
							d.underFails = 0
							d.underScale = 0
						} else {
							d.underProbeFailed()
						}
					}
				case search.TrialOver:
					if !settled && s.Extends < maxPhaseExtends {
						// Temps are still moving toward the candidate's
						// equilibrium; keep observing so the commit decision
						// reflects the settled state, not the transient.
						s.Extends++
						d.trialStart = time.Now()
						endTrial = false
						break
					}
					if d.overDir < 0 && d.tempsRising(read) {
						// A quieter step whose temps are still climbing has
						// an unsafely hotter equilibrium: hold the incumbent
						// and pause probing.
						d.overDir = 1
						d.overFails = 0
						d.overHoldUntil = time.Now().Add(8 * settleDur)
						break
					}
					switch search.EvaluateOverStep(uRef, duties, d.Groups.CommitPWMThresh, os, s.BaseOS, d.overDir) {
					case search.OverCommit:
						commit = true
						d.overFails = 0
					case search.OverEscalate:
						d.overFails++
					case search.OverFlipDown:
						d.overDir = -1
						d.overFails++
					case search.OverConverged:
						// The incumbent is the converged regime: hold it
						// and pause probing.
						d.overDir = 1
						d.overFails = 0
						d.overHoldUntil = time.Now().Add(8 * settleDur)
					}
					if !commit && d.overFails >= 3 {
						// Neither direction improves on the tested level:
						// converged. Hold it and pause probing.
						d.overDir = 1
						d.overFails = 0
						d.overHoldUntil = time.Now().Add(8 * settleDur)
					}
				default:
					// Mixed explore: only commit a perturbation that keeps
					// every raw target met and never raises duty — discovery
					// in the comfort band must not trade quiet for noise or
					// drift the cell away from its tested reference.
					commit = search.ShouldCommit(uRef, duties, d.Groups.CommitPWMThresh) &&
						os == 0 && !miss && search.DutiesNotAboveRef(uRef, duties)
				}
				if debugTrials {
					fmt.Printf("DEBUG settle mode=%d dir=%d phase=%d extends=%d os=%.2f baseOS=%.2f commit=%v end=%v cand=%.2v uRef=%.2v fails=%d cpu=%.1f\n",
						s.Mode, d.overDir, s.Phase, s.Extends, os, s.BaseOS, commit, endTrial, duties, uRef, d.overFails, read.Temps["cpu"])
				}
				if commit {
					k := profile.Knot{X: x, TAmb: read.TAmb, U: append([]float64(nil), duties...), U0: append([]float64(nil), uRef...)}
					d.Prof.AppendKnot(k)
					_ = d.Prof.Save()
					copy(d.uRef, duties)
				}
				if !endTrial {
					return nil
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

func (d *Daemon) settleDuration() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	return time.Duration(d.Groups.SettleSec * float64(time.Second))
}

// underProbeFailed records a step-down probe that did not settle: the next
// probe steps half as deep, and after repeated failures the descent backs
// off so the cell holds its quietest tested level.
func (d *Daemon) underProbeFailed() {
	d.underFails++
	d.underScale /= 2
	if d.underScale < 1.0/32 {
		d.underScale = 1.0 / 32
	}
	if d.underFails >= 5 {
		d.underConverged()
	}
}

// underConverged holds the cell's current quietest tested level and pauses
// further step-down probes until the context, targets, or feedback change.
func (d *Daemon) underConverged() {
	d.underFails = 0
	d.underScale = 0
	d.underHoldUntil = time.Now().Add(8 * d.settleDuration())
}

// applyCapVector pins case fans and GPU fans at full speed. The hard-cap
// branch returns before the normal GPU curve tick, so the GPU fans must be
// forced here or their last (possibly zero) duty freezes in place while the
// cap is active.
func (d *Daemon) applyCapVector(n int) {
	for i := 0; i < n; i++ {
		_ = d.writeGroupDuty(i, 1)
	}
	d.GPUCtl.ForceAll(100)
	for i := range d.GPUCtl.Duty {
		_ = d.Backend.WriteGPUFan(i, 100)
	}
}

// belowCapWithMargin reports whether every capped temp sits at least
// hardCapReleaseMarginC below its hard cap.
func (d *Daemon) belowCapWithMargin(temps map[string]float64, cap config.TempTargets) bool {
	const hardCapReleaseMarginC = 3
	checks := map[string]float64{"cpu": cap.CPU, "gpu0": cap.GPU0, "gpu1": cap.GPU1}
	for k, lim := range checks {
		if lim <= 0 {
			continue
		}
		t, ok := temps[k]
		if !ok || t >= lim-hardCapReleaseMarginC {
			return false
		}
	}
	return true
}

// tempsRising reports whether any monitored temp climbed more than
// tempSettledDeltaC since the previous tick. For a held duty vector, rising
// temps mean the equilibrium sits above the current state; falling temps
// mean it sits below, so the current reading is the worst case.
func (d *Daemon) tempsRising(r sensors.Reading) bool {
	const tempRisingDeltaC = 0.5
	for k, v := range r.Temps {
		if p, ok := d.prevTemps[k]; ok && v-p > tempRisingDeltaC {
			return true
		}
	}
	return false
}

// tempsSettled reports whether every monitored temp moved less than
// tempSettledDeltaC since the previous tick. A/B trials are only sound when
// measured from a thermally settled baseline: from a rising or falling
// transient, a step-down candidate looks free because its equilibrium
// overshoot has not materialized yet, which is what made the old ratchet
// undershoot, trip the hard cap, and climb again forever.
func (d *Daemon) tempsSettled(r sensors.Reading) bool {
	const tempSettledDeltaC = 0.5
	defer func() { d.prevTemps = r.Temps }()
	if d.prevTemps == nil {
		return false
	}
	for k, v := range r.Temps {
		p, ok := d.prevTemps[k]
		if !ok {
			return false
		}
		if v-p > tempSettledDeltaC || p-v > tempSettledDeltaC {
			return false
		}
	}
	return len(r.Temps) > 0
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
			CPU: math.Abs(x.CPU - k.X.CPU), GPU0: math.Abs(x.GPU0 - k.X.GPU0), GPU1: math.Abs(x.GPU1 - k.X.GPU1),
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
	// New targets invalidate the converged-regime backoff and probe state.
	d.overDir = 1
	d.overFails = 0
	d.overHoldUntil = time.Time{}
	d.underFails = 0
	d.underScale = 0
	d.underHoldUntil = time.Time{}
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
