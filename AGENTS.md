# AGENTS.md

bowwowstream streams to RTMP/RTMPS servers from small Linux machines, first of all Muse's VM: one or two CPUs' worth of
time, no GPU, ffmpeg installed, non-HTTP TCP allowed per destination only after the user permits it, no UDP, and only
`/home/hatch` kept when the VM is replaced (docs/muse.md).

To stream for a user, follow skills/bowwowstream/SKILL.md. The notes below are for working on the code.

## Layout

- `main.go`: the commands (`stream`, `doctor`, `presets`, `update`) and running ffmpeg.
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
- `gofmt`, `go vet ./...` and `go test -race ./...` pass; `sh scripts/e2e.sh` streams to a local ffmpeg server.
- A release is a tag `vX.Y.Z` on main; CI publishes the archives and SHA256SUMS. Never move a published tag.
