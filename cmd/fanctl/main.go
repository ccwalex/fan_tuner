package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/alexpy/fan_optimizer/internal/config"
	"github.com/alexpy/fan_optimizer/internal/discover"
)

func main() {
	socket := flag.String("socket", "data/fan-daemon.sock", "daemon unix socket")
	groupsPath := flag.String("groups", "config/groups.example.json", "for data_dir default")
	flag.Parse()
	args := flag.Args()
	if len(args) == 0 {
		usage()
		os.Exit(1)
	}

	var groups config.GroupsConfig
	_ = config.LoadJSON(*groupsPath, &groups)
	groups.Defaults()
	if *socket == "/run/fan-daemon.sock" && groups.SocketPath != "" {
		*socket = groups.SocketPath
	}

	cmd := args[0]
	switch cmd {
	case "too-loud", "too-hot", "observe", "seed-done":
		send(*socket, map[string]string{"cmd": cmd})
	case "status":
		send(*socket, map[string]string{"cmd": "status"})
	case "target":
		setTargets(*socket, *groupsPath, args[1:])
	case "gpu":
		if len(args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: fanctl gpu set --config path")
			os.Exit(1)
		}
		if args[1] == "set" && len(args) >= 3 && args[2] == "--config" && len(args) >= 4 {
			send(*socket, map[string]string{"cmd": "reload-gpu", "path": args[3]})
		} else {
			fmt.Fprintln(os.Stderr, "usage: fanctl gpu set --config config/gpu_curve.json")
			os.Exit(1)
		}
	case "discover":
		if runtime.GOOS != "linux" {
			fmt.Fprintln(os.Stderr, "discover requires Linux sysfs (/sys/class/hwmon)")
			os.Exit(1)
		}
		outPath := "config/groups.discovered.json"
		if len(args) >= 2 {
			outPath = args[1]
		}
		headers, err := discover.ScanPWM()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if len(headers) == 0 {
			fmt.Fprintln(os.Stderr, "no pwm controls found; check pwmconfig / permissions")
			os.Exit(1)
		}
		cfg := discover.DefaultGroupsConfig(headers)
		// preserve targets from example if merging manually later
		cfg.TempTargetsC = config.TempTargets{CPU: 75, GPU0: 78, GPU1: 78}
		cfg.TempHardCapC = config.TempTargets{CPU: 95, GPU0: 83, GPU1: 83}
		if err := config.SaveJSON(outPath, cfg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		for _, h := range headers {
			fmt.Printf("%s %s pwm%d rpm=%d label=%q\n", h.Hwmon, h.HwmonName, h.PWM, h.FanRPM, h.Label)
		}
		fmt.Println("wrote", outPath, "—", len(cfg.Groups), "groups (one per PWM header; daisy-chain = one group)")
	case "sim-load":
		// sim-only helper via raw json extension
		if len(args) < 4 {
			fmt.Fprintln(os.Stderr, "usage: fanctl sim-load cpu gpu0 gpu1 (fractions)")
			return
		}
		send(*socket, map[string]string{
			"cmd": "sim-load", "cpu": args[1], "gpu0": args[2], "gpu1": args[3],
		})
	default:
		usage()
		os.Exit(1)
	}
}

func send(socket string, msg map[string]string) {
	conn, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer conn.Close()
	b, _ := json.Marshal(msg)
	_, _ = conn.Write(b)
	out, err := io.ReadAll(conn)
	if err != nil && len(out) == 0 {
		fmt.Fprintln(os.Stderr, "read:", err)
		os.Exit(1)
	}
	fmt.Println(string(out))
}

// setTargets parses "cpu=80 gpu0=82 hard:cpu=95" style args, persists to the
// groups JSON, and pushes the change to the running daemon. A "hard:" prefix
// marks a hard-cap value; --hard makes every unprefixed value a cap.
func setTargets(socket, groupsPath string, args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, `usage: fanctl target [--hard] [--no-save] cpu=80 gpu0=82 gpu1=82
       fanctl target cpu=85 gpu0=85 hard:gpu0=92   # raise target and its cap together`)
		os.Exit(1)
	}
	var targets, hard config.TempTargets
	hardDefault := false
	save := true
	for _, a := range args {
		switch a {
		case "--hard":
			hardDefault = true
			continue
		case "--no-save":
			save = false
			continue
		}
		isHard := hardDefault
		if rest, ok := strings.CutPrefix(a, "hard:"); ok {
			isHard = true
			a = rest
		} else if rest, ok := strings.CutPrefix(a, "target:"); ok {
			isHard = false
			a = rest
		}
		k, v, ok := strings.Cut(a, "=")
		if !ok {
			fmt.Fprintf(os.Stderr, "bad arg %q (want sensor=value or hard:sensor=value)\n", a)
			os.Exit(1)
		}
		var f float64
		if _, err := fmt.Sscanf(v, "%f", &f); err != nil {
			fmt.Fprintf(os.Stderr, "bad value %q for %s\n", v, k)
			os.Exit(1)
		}
		dst := &targets
		if isHard {
			dst = &hard
		}
		switch strings.ToLower(k) {
		case "cpu":
			dst.CPU = f
		case "gpu0":
			dst.GPU0 = f
		case "gpu1":
			dst.GPU1 = f
		default:
			fmt.Fprintf(os.Stderr, "unknown sensor %q (cpu, gpu0, gpu1)\n", k)
			os.Exit(1)
		}
	}

	if save {
		var cfg config.GroupsConfig
		if err := config.LoadJSON(groupsPath, &cfg); err != nil {
			fmt.Fprintln(os.Stderr, "groups:", err)
			os.Exit(1)
		}
		cfg.Defaults()
		if err := cfg.MergeTargets(targets, hard); err != nil {
			fmt.Fprintln(os.Stderr, err)
			fmt.Fprintln(os.Stderr, "hint: set the hard cap in the same call, e.g. hard:cpu=95")
			os.Exit(1)
		}
		if err := config.SaveJSON(groupsPath, cfg); err != nil {
			fmt.Fprintln(os.Stderr, "save:", err)
			os.Exit(1)
		}
		fmt.Printf("saved %s: targets cpu=%.0f gpu0=%.0f gpu1=%.0f (hard cpu=%.0f gpu0=%.0f gpu1=%.0f)\n",
			groupsPath,
			cfg.TempTargetsC.CPU, cfg.TempTargetsC.GPU0, cfg.TempTargetsC.GPU1,
			cfg.TempHardCapC.CPU, cfg.TempHardCapC.GPU0, cfg.TempHardCapC.GPU1)
	}

	msg := map[string]string{"cmd": "set-targets"}
	add := func(key string, v float64) {
		if v > 0 {
			msg[key] = fmt.Sprintf("%g", v)
		}
	}
	add("cpu", targets.CPU)
	add("gpu0", targets.GPU0)
	add("gpu1", targets.GPU1)
	add("cpu_hard", hard.CPU)
	add("gpu0_hard", hard.GPU0)
	add("gpu1_hard", hard.GPU1)
	send(socket, msg)
}

func usage() {
	fmt.Println(`fanctl commands:
  discover [out.json]   — scan hwmon, one group per PWM (daisy-chained fans share one PWM)
  status                — live temps, duties, targets, current control action
  target cpu=85 gpu0=85 hard:gpu0=92
                        — raise/lower temp targets (saved to groups JSON + applied live)
                          hard:sensor=N sets that sensor's hard cap in the same call
  too-loud
  too-hot
  observe
  seed-done
  gpu set --config <path>`)
}