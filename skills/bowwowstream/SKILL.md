---
name: bowwowstream
description: Stream live to YouTube, Twitch, Facebook or any RTMP/RTMPS server from a Linux machine without a GPU, such as Muse's VM, with bowwowstream and the ffmpeg already there. Covers setting it up, checking the network path, keeping the stream key safe, a background stream that keeps going and comes back after the VM is replaced, changing its picture, caption and sounds (generated images, synthesized speech WAVs) from the command line while it runs, one-off streams of a file or a test card, watching and stopping. Use when given github.com/k2wanko/bowwowstream, or asked to go live, stream, broadcast or restream to an rtmp:// or rtmps:// URL (配信して、ライブ配信、YouTube Live に流して、Twitch で配信、RTMP、ストリームキー). Not for recording, editing video, or receiving a stream.
---

# Streaming with bowwowstream

bowwowstream sends video to an RTMP or RTMPS server. ffmpeg encodes (H.264 and AAC); bowwowstream connects, directly
or through an HTTP proxy, and reconnects when the connection breaks. The paths below are Muse's, where only
`/home/hatch` survives a replaced VM; elsewhere put `$HOME` in place of `/home/hatch`.

| What | Where |
|---|---|
| this skill (a clone of the repository) | `/home/hatch/bowwowstream/` |
| stream keys, one file each, mode 600 | `/home/hatch/.config/bowwowstream/<service>.key` |
| the background stream's settings, picture, queue, status and log | `/home/hatch/.local/state/bowwowstream/` |
| logs of one-off streams | `/home/hatch/bowwowstream-runs/` |

## 1. Set up, every time

```sh
mkdir -p /home/hatch/.config/bowwowstream /home/hatch/bowwowstream-runs && chmod 700 /home/hatch/.config/bowwowstream
if [ -d /home/hatch/bowwowstream/.git ]; then git -C /home/hatch/bowwowstream pull -q --ff-only
else git clone -q --depth 1 https://github.com/k2wanko/bowwowstream /home/hatch/bowwowstream; fi
[ -x ~/.local/bin/bowwowstream ] || curl -fsSL https://raw.githubusercontent.com/k2wanko/bowwowstream/main/install.sh | sh
~/.local/bin/bowwowstream update
~/.local/bin/bowwowstream resume
```

Call it as `~/.local/bin/bowwowstream`, which is often not on an agent's PATH. `resume` starts the background stream
again if it was on and is not running, for example after Muse replaced the VM; it does nothing otherwise. Run it at
the start of every session, because Muse has no service manager: the lines that `start` adds to `~/.bashrc` and
`~/.profile` bring it back only when a shell reads them.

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

### The background stream (the usual way)

`start` runs one encoder in the background and keeps the connection up while you change what it shows and plays.
Changing the picture, the caption or the sounds never reconnects, so viewers see no break.

```sh
bws=~/.local/bin/bowwowstream
$bws start --preset low --key-file /home/hatch/.config/bowwowstream/youtube.key rtmps://a.rtmps.youtube.com/live2
$bws image /home/hatch/out/cover.png        # PNG, JPEG, WebP...; scaled and padded to the stream's size
$bws caption "今日の配信テーマ"             # a line of text at the bottom; --clear removes it
$bws play /home/hatch/out/talk-001.wav      # queued; plays after what is queued already, silence when empty
$bws status                                  # what it shows and plays, speed, and the queue
```

- Without a picture it shows black; without sounds it sends silence. Both keep the stream valid.
- `play` takes any format ffmpeg reads (WAV from speech synthesis, MP3...). It copies the file into the queue, so
  you can overwrite or delete yours at once. `queue` lists it, `queue clear` empties it, `skip` cuts the sound playing.
- `image` copies the picture too; write a new file and run `image` again to change it.
- `start` saves the URL and options; the key is kept by path (or moved to `stream.key` there, mode 600, if it came in
  the URL or `BOWWOW_STREAM_KEY`). A later plain `start` or `resume` streams the same way. To change options, `stop`
  first, then `start` with the new ones.
- Captions need a font with the user's characters. Muse's ffmpeg falls back to a font without Japanese glyphs, so for
  Japanese give `--font` a CJK font file the user has (for example a Noto Sans CJK `.otf` in `/home/hatch/fonts/`).
  If drawing the caption fails, the stream goes on without it and the log says why.
- It keeps reconnecting while it is on. A refused or wrong key is the exception: it switches itself off, `status`
  shows the reason, and trying again will not help until the key is fixed.
- `stop` ends it and keeps it off, also across VMs. `autostart off` removes the lines from `~/.bashrc` and `~/.profile`.

### A one-off stream

For a single file, or when a background stream is not wanted, `stream` runs in the foreground until the input ends:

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
| a caption over the picture | `--text "..."` (needs ffmpeg's drawtext and a font; doctor says) |
| an H.264/AAC file as it is | `--preset copy FILE` (least CPU) |
| video from another program's output | `-` as the input reads anything ffmpeg can from stdin; `--flv -` sends FLV already encoded |

Give `--duration` unless the user asked for no end. Stop it with `kill -INT "$(cat "$run.pid")"`. Only one stream
can use a stream key at a time, so do not run `stream` while the background stream is on.

## 5. Watch and stop

- `~/.local/bin/bowwowstream status` (or `--json`): state, the bitrate and speed, the picture, the caption, the sound
  playing and the queue. It exits with 3 when the stream should be running and is not; run `resume` then.
- `~/.local/bin/bowwowstream logs -n 30`: every 10 seconds the daemon logs the media time sent, the bitrate and the speed.
- `speed` below 1.0x and the warning "slower than real time": the CPU cannot keep up. `stop`, then `start` again with
  `--preset low`, `--fps 24` or `--x264-preset ultrafast`. Muse gives one or two CPUs' worth of time.
- `connecting failed` or `the connection broke`: it retries by itself. If the log shows repeated permission or proxy
  errors, run doctor again and tell the user what to allow.
- `the server hung up instead of starting the stream` or `server refused publish`: the key is wrong or expired, or the
  stream is not set up on the service (YouTube needs a live stream ready in Studio). Ask the user to check the key.
- Stop: `~/.local/bin/bowwowstream stop`.

Tell the user, in a line, that the stream is live and where to watch it. Do not paste the log.
