# AGENTS.md

bowwowstream streams to RTMP/RTMPS servers from small Linux machines, first of all Muse's VM: one or two CPUs' worth of
time, no GPU, ffmpeg installed, non-HTTP TCP allowed per destination only after the user permits it, no UDP, and only
`/home/hatch` kept when the VM is replaced (docs/muse.md).

To stream for a user, follow skills/bowwowstream/SKILL.md. The notes below are for working on the code.

## Layout

- `main.go`: the commands (`stream`, `doctor`, `presets`, `update`) and running ffmpeg.
- `cmd_live.go`: the background stream's commands (`start`, `stop`, `status`, `image`, `play`, `queue`, `skip`,
  `caption`, `logs`, `resume`, `autostart`, and the hidden `daemon`) and the autostart lines.
- `cmd_hook.go`: `muse-hook`, the Muse runtime hook that runs `resume` every 5 seconds and survives restarts.
- `internal/live`: the state directory (config, status, picture, caption, queue, lock, log) and the daemon: one ffmpeg
  that reads raw frames on fd 3 and PCM on fd 4, fed in real time, so swaps never reconnect.
- `internal/ffmpeg`: the presets and the ffmpeg arguments: H.264 (x264, a keyframe every 2 s) and AAC in FLV on stdout.
- `internal/flv`: reading FLV tags from the pipe.
- `internal/rtmp`: the RTMP client: handshake, chunk stream, AMF0 commands, publish, pings and acknowledgements.
  `rtmptest` is an ingest server for tests.
- `internal/netx`: URL parsing (the last path element is the key), direct TCP, HTTP CONNECT, TLS.
- `internal/publish`: sending tags, keeping metadata and sequence headers, reconnecting at a keyframe.
- `internal/doctor`: the checks `doctor` prints.

## Rules

- The stream key never reaches a log, an error message or `--dry-run` output: use `Endpoint.Redacted`.
- No dependency outside the standard library unless it saves a lot; the binary stays static (`CGO_ENABLED=0`).
- `gofmt`, `go vet ./...` and `go test -race ./...` pass; `sh scripts/e2e.sh` and
  `sh scripts/e2e-live.sh` stream to a local ffmpeg server.
- A release is a tag `vX.Y.Z` on main; CI publishes the archives and SHA256SUMS. Never move a published tag.
