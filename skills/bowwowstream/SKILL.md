---
name: bowwowstream
description: Stream video live to YouTube, Twitch, Facebook or any RTMP/RTMPS server from a Linux machine without a GPU, such as Muse's VM, with bowwowstream and the ffmpeg already there. Covers setting it up, checking the network path, keeping the stream key safe, streaming a file, a still with audio, or a test card, watching the stream and stopping it. Use when given github.com/k2wanko/bowwowstream, or asked to go live, stream, broadcast or restream to an rtmp:// or rtmps:// URL (配信して、ライブ配信、YouTube Live に流して、Twitch で配信、RTMP、ストリームキー). Not for recording, editing video, or receiving a stream.
---

# Streaming with bowwowstream

bowwowstream sends video to an RTMP or RTMPS server. ffmpeg encodes (H.264 and AAC); bowwowstream connects, directly
or through an HTTP proxy, and reconnects when the connection breaks. The paths below are Muse's, where only
`/home/hatch` survives a replaced VM; elsewhere put `$HOME` in place of `/home/hatch`.

| What | Where |
|---|---|
| this skill (a clone of the repository) | `/home/hatch/bowwowstream/` |
| stream keys, one file each, mode 600 | `/home/hatch/.config/bowwowstream/<service>.key` |
| logs and the running stream's pid | `/home/hatch/bowwowstream-runs/` |

## 1. Set up, every time

```sh
mkdir -p /home/hatch/.config/bowwowstream /home/hatch/bowwowstream-runs && chmod 700 /home/hatch/.config/bowwowstream
if [ -d /home/hatch/bowwowstream/.git ]; then git -C /home/hatch/bowwowstream pull -q --ff-only
else git clone -q --depth 1 https://github.com/k2wanko/bowwowstream /home/hatch/bowwowstream; fi
[ -x ~/.local/bin/bowwowstream ] || curl -fsSL https://raw.githubusercontent.com/k2wanko/bowwowstream/main/install.sh | sh
~/.local/bin/bowwowstream update
```

Call it as `~/.local/bin/bowwowstream`, which is often not on an agent's PATH.

## 2. What the user gives

- **The server URL.** YouTube: `rtmps://a.rtmps.youtube.com/live2`. Twitch: `rtmp://live.twitch.tv/app` (Twitch's
  ingest is RTMP; prefer a nearby ingest the user names). Facebook: `rtmps://live-api-s.facebook.com:443/rtmp`. If the
  user gives a full URL with the key in it, split it: the last path element is the key.
- **The stream key.** A secret: whoever has it can stream on the user's channel.
  - Write it to the key file without echoing it: `umask 077; printf '%s' "$KEY" > /home/hatch/.config/bowwowstream/youtube.key`.
    Never put it in a command line, a log, memory, a note, or a reply. bowwowstream masks it in its own logs.
  - If the user pasted it in the chat, say once that it now sits in the conversation, and that they can reset it in
    the service's dashboard after the stream if that worries them.
- **What to stream.** A file (from the Library or a path), a still image with music, or a URL ffmpeg reads. Stream
  only what the user has the right to broadcast.

## 3. Check the path before the first stream

```sh
~/.local/bin/bowwowstream doctor rtmps://a.rtmps.youtube.com/live2
```

It sends no key. Read what it says and act on it:

- `direct TCP ... NG`: Muse blocks connections that are not HTTP until the user allows them. Ask the user to open
  Settings > Permissions and set **Other TCP connections** from Deny to **Ask**, then run doctor again and have them
  approve the card for the ingest's address with **Always allow** (with Allow once, every reconnect asks again).
- `DNS ... NG` with no proxy: ask them to allow **External DNS lookups** too.
- `TLS ... NG` and an issuer that is not a public CA: something inspects TLS on that path; use the other path that
  doctor shows working (`--transport direct` or `--transport proxy`).
- `RTMP handshake and connect ... ok`: ready. Use the transport its hint names.

UDP never leaves a Muse VM, so SRT and WebRTC are not options; RTMP and RTMPS are.

## 4. Stream

Test first with the test card for a minute and ask the user whether it shows on their channel's live dashboard:

```sh
~/.local/bin/bowwowstream stream --test-pattern --duration 1m \
  --key-file /home/hatch/.config/bowwowstream/youtube.key rtmps://a.rtmps.youtube.com/live2
```

Then the real stream, in the background so that your turn can end, with its log and pid kept:

```sh
run=/home/hatch/bowwowstream-runs/$(date +%Y%m%d-%H%M%S)
nohup ~/.local/bin/bowwowstream stream --loop --duration 2h \
  --key-file /home/hatch/.config/bowwowstream/youtube.key \
  /home/hatch/videos/show.mp4 rtmps://a.rtmps.youtube.com/live2 > "$run.log" 2>&1 &
echo $! > "$run.pid"
```

| The user wants | Options |
|---|---|
| a video file, once | `FILE` |
| a video file, over and over | `--loop FILE` |
| a still picture with music | `--image PIC --audio MUSIC --loop` |
| a still picture, silent | `--image PIC` |
| a caption over the picture | `--text "..."` (needs ffmpeg's drawtext and a font; doctor says) |
| an H.264/AAC file as it is | `--preset copy FILE` (least CPU) |

Always give `--duration` unless the user asked for no end, so that a forgotten stream stops by itself. A replaced VM
ends the stream too: there is no service manager to start it again.

## 5. Watch and stop

- `tail -n 20 "$run.log"`: every 10 seconds bowwowstream logs the media time sent, the bitrate and the speed.
- `speed` below 1.0x and the warning "slower than real time": the CPU cannot keep up. Stop and start again with
  `--preset low`, or `--fps 24`. Muse gives one or two CPUs' worth of time.
- `the connection broke ... reconnecting`: it reconnects by itself. If the log shows repeated permission or proxy
  errors, run doctor again and tell the user what to allow.
- `server refused publish: NetStream.Publish.BadName`: the key is wrong or the event is not ready (YouTube needs a
  live event or its "go live" page open). It is not retried; ask the user to check the key.
- Stop: `kill -INT "$(cat "$run.pid")"`. It ends the stream politely.

Tell the user, in a line, that the stream is live, where to watch it, and when it will stop. Do not paste the log.
