# bowwowstream

Stream over RTMP/RTMPS from a Linux machine with few CPUs, no GPU, no display and a restricted network. Its first
target is the VM of [Muse](https://muse.ai/).

[日本語](README.md) · English

- **One static binary** for x86-64 and arm64 Linux; no glibc version, Python or package manager needed.
- **ffmpeg encodes, bowwowstream sends.** ffmpeg writes H.264/AAC FLV to a pipe; bowwowstream speaks RTMP. Muse's VM
  has ffmpeg.
- **Gets through restricted networks:** a direct TCP connection or an HTTP CONNECT tunnel (`HTTPS_PROXY`,
  `NO_PROXY`, `--proxy`), with TLS for RTMPS.
- **Reconnects:** after a break it sends the metadata and decoder configuration again and resumes at a keyframe.
- **Keeps the key out of sight:** `--key-file` or `BOWWOW_STREAM_KEY`; logs mask it.
- **`doctor`** checks the CPU (including whether x264 uses AVX-512), ffmpeg, DNS, the direct path, the proxy, TLS and RTMP connect, and says what to allow.
  It never sends the key.

> To an agent: if you are given this repository and asked to stream, read
> [skills/bowwowstream/SKILL.md](skills/bowwowstream/SKILL.md) and follow it.

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/k2wanko/bowwowstream/main/install.sh | sh
```

It installs `~/.local/bin/bowwowstream` after checking the archive against `SHA256SUMS`. Run it again, or
`bowwowstream update`, to update. To build from source: `go build .` with Go 1.22 or later.

## Use

```sh
bowwowstream doctor rtmps://a.rtmps.youtube.com/live2
bowwowstream stream --test-pattern --duration 1m --key-file ~/.youtube.key rtmps://a.rtmps.youtube.com/live2
bowwowstream stream --loop --key-file ~/.youtube.key video.mp4 rtmps://a.rtmps.youtube.com/live2
bowwowstream stream --image cover.png --audio radio.mp3 --loop --key-file ~/.youtube.key rtmps://a.rtmps.youtube.com/live2
ffmpeg -re -i in.mp4 -c:v libx264 -g 60 -c:a aac -f flv - | bowwowstream stream --flv - rtmp://live.twitch.tv/app/KEY
```

`bowwowstream stream -h` lists every option; `bowwowstream presets` the presets (low 480p30, medium 720p30, high
1080p30, copy).

## On Muse

RTMP and RTMPS are non-HTTP TCP on Muse. In Settings > Permissions, set **Other TCP connections** from Deny to Ask,
then approve the ingest's card with **Always allow**. UDP does not leave the VM, so SRT and WebRTC are out. Only
`/home/hatch` survives a replaced VM. See [docs/muse.md](docs/muse.md) (in Japanese) for the research and sources.
