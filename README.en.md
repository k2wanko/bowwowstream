# bowwowstream

Stream over RTMP/RTMPS from a Linux machine with few CPUs, no GPU, no display and a restricted network. Its first
target is the VM of [Muse](https://muse.ai/).

[日本語](README.md) · English

- **One static binary** for x86-64 and arm64 Linux; no glibc version, Python or package manager needed.
- **ffmpeg encodes, bowwowstream sends.** ffmpeg writes H.264/AAC FLV to a pipe; bowwowstream speaks RTMP. Muse's VM
  has ffmpeg.
- **Gets through restricted networks:** a direct TCP connection or an HTTP CONNECT tunnel (`HTTPS_PROXY`,
  `NO_PROXY`, `--proxy`), with TLS for RTMPS.
- **Reconnects:** after a break, or when a proxy silently stops passing data for 15 seconds, it sends the metadata
  and decoder configuration again and resumes at a keyframe. The background stream also opens a new connection every
  110 minutes without ending the stream, because Muse's network drops connections after about two hours.
- **Keeps the key out of sight:** `--key-file` or `BOWWOW_STREAM_KEY`; logs mask it.
- **Runs in the background and comes back:** `start` keeps one encoder streaming while you swap the picture, the
  caption and queued sounds (WAV, MP3...) from the command line, without reconnecting. Its state lives in the home
  directory, so `resume`, or the lines it adds to `~/.bashrc` and `~/.profile`, start it again in a new VM.
- **Talks with an avatar:** idle and talk clips with the head lined up between them, a mouth that follows the
  loudness of the voice, a priority queue (reply > comment > chat) with interruptions, background music that goes
  down while talking, and watchdogs that go back to idle or restart the encoder when something hangs. Commands come
  from the command line, a local HTTP interface, a watched folder or standard input.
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

Talking with an avatar (see the Japanese README for `avatar.json` and the HTTP interface):

```sh
bowwowstream avatar check ./pack && bowwowstream avatar ./pack
bowwowstream bgm bgm.mp3 --volume 0.3 --duck 0.25
bowwowstream say reply.wav --priority reply --caption "Hello"
bowwowstream say urgent.wav --now
bowwowstream idle
```

The background stream:

```sh
bowwowstream start --preset low --key-file ~/.youtube.key rtmps://a.rtmps.youtube.com/live2
bowwowstream image cover.png           # black until a picture is set
bowwowstream caption "Today's topic"   # --clear removes it; --font FILE on start for other scripts
bowwowstream play talk-001.wav bgm.mp3  # queued; silence while the queue is empty
bowwowstream status                     # exit status 3 when it should be running and is not
bowwowstream queue | queue clear | skip | logs -f | resume | autostart off | stop
```

A wrong stream key makes YouTube hang up after publish; bowwowstream reports that as a key problem, does not retry,
and exits 1. It also exits 1 when ffmpeg cannot open the input, with ffmpeg's last error.

`bowwowstream stream -h` lists every option; `bowwowstream presets` the presets (low 480p30, medium 720p30, high
1080p30, copy).

### Live comments

```sh
bowwowstream comments youtube key < youtube-api.key            # once: a YouTube Data API v3 key, read from stdin
bowwowstream comments youtube --video https://youtu.be/VIDEO_ID  # once: which stream (or --channel @handle)
bowwowstream comments --since 2026-12-14T18:58:01.123+09:00     # comments after that time; waits while there are none
```

One line per comment: time, name, `[tags]`, text (or `--json`). Pass the last line's time as the next `--since`, or
leave it out to read on after what was printed last. `--timeout 5m` caps the wait, `--once` does not wait. Reading the
chat costs 5 quota units a poll (10,000 a day by default); bowwowstream never polls faster than YouTube asks and keeps
its place between runs. Twitch and X live are planned under the same command.

## On Muse

RTMP and RTMPS are non-HTTP TCP on Muse. In Settings > Permissions, set **Other TCP connections** from Deny to Ask,
then approve the ingest's card with **Always allow**. UDP does not leave the VM, so SRT and WebRTC are out. Only
`/home/hatch` survives a replaced VM; the background stream keeps its state in `~/.local/state/bowwowstream/`.
Muse has no systemd; `bowwowstream muse-hook` writes a Muse hook script (polled every 5 seconds by the runtime,
without the model, and kept across restarts) that runs `resume`, so the stream is back within seconds of a restart. Muse's default font has no Japanese; pass `--font` for Japanese captions. See [docs/muse.md](docs/muse.md) (in Japanese) for the research and sources.
