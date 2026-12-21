# fan_optimizer

CPU-light Go daemon: empirical case/CPU fan groups + human GPU curve.

## Build

```bash
CGO_ENABLED=0 go build -o fan-daemon ./cmd/fan-daemon
CGO_ENABLED=0 go build -o fanctl ./cmd/fanctl
```

Cross-compile for Linux:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o fan-daemon ./cmd/fan-daemon
```

## Sim (no hardware)

```bash
./fan-daemon -sim -groups config/groups.example.json
```

## Config

- `config/groups.example.json` — PWM groups, optional per-group `min_pwm`, TDP, targets
- `config/gpu_curve.json` — GPU `t_on`, slew, scale
- `config/human.json` — noise weight, search aggression

Profile knots: `data/profile.json`

## Auto-detect fan groups

**Daisy-chained / splitter fans** share one motherboard PWM header → the kernel exposes **one** `pwmN` file. Discovery creates **one optimizer group** for that header (all chained fans move together).

Discovery does **not** know “front vs rear” — only physical PWM outputs. On the Linux PC:

```bash
sudo fanctl discover config/groups.json
```

Review the list, merge two headers into one group in JSON only if BIOS syncs them separately but they should move together (put multiple entries in `channels`).

## GPU curve web UI

Stdlib HTTP only, bind localhost by default.

**With daemon** (applies immediately):

```bash
./fan-daemon -groups config/groups.example.json -web 127.0.0.1:8765
```

Open http://127.0.0.1:8765 — case-fan **min PWM** sliders per group, plus GPU sliders for `t_on`, `t_off`, min duty, `t_full`, scale, ramp slew. Preview curve chart. **Save** writes the relevant JSON and reloads the daemon (`reload-groups` / `reload-gpu`).

The page also has a **Temp targets** card (per-sensor target and hard cap, applied live) and a **Live status** card that polls the daemon every 2 s and shows mode, current action, temps vs targets, duties, and load.

**Standalone** (daemon must already be running for apply via socket):

```bash
./fan-web -addr 127.0.0.1:8765 -gpu config/gpu_curve.json
```

Do not expose the UI on `0.0.0.0` without a reverse proxy and auth.

## fanctl

```bash
fanctl status                          # live temps, duties, targets, current action
fanctl target cpu=85 gpu0=85 gpu1=85   # raise targets (saved to JSON + applied live)
fanctl target cpu=88 hard:cpu=98       # raise a target and its hard cap together
fanctl too-loud
fanctl too-hot
fanctl observe
fanctl gpu set --config config/gpu_curve.json
```

`fanctl status` prints the daemon's live snapshot as JSON: mode, uptime, what the
control loop is currently doing (`action`), per-sensor temps with the active
targets and hard caps, per-group duties and `min_pwm` floors, normalized load,
and the human feedback knobs.

**Raising targets**: `temp_targets_c` must stay below `temp_hard_cap_c`, so a
raise that crosses the cap has to move both — use `hard:cpu=98` in the same
command. The daemon applies the change on the next tick; no restart needed.
You can also edit `config/groups.example.json` and run `fanctl target` or
restart, or use the web UI's **Temp targets** card.

## systemd

See `deploy/fan-daemon.service`