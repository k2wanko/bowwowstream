#!/bin/sh
# Runs the background stream against ffmpeg acting as an RTMP server: starts it, swaps the picture and the
# caption, plays two sounds and skips one, stops it, and checks what arrived.
# usage: sh scripts/e2e-live.sh [path/to/bowwowstream]
set -eu
bin=${1:-bowwowstream}
work=$(mktemp -d)
export BOWWOW_HOME="$work/state"
cleanup() { "$bin" stop >/dev/null 2>&1 || true; rm -rf "$work"; }
trap cleanup EXIT
port=19351
ffmpeg -hide_banner -loglevel error -f lavfi -i color=red:size=320x240 -frames:v 1 "$work/red.png"
ffmpeg -hide_banner -loglevel error -f lavfi -i color=blue:size=320x240 -frames:v 1 "$work/blue.png"
ffmpeg -hide_banner -loglevel error -f lavfi -i sine=frequency=440:duration=3 "$work/short.wav"
ffmpeg -hide_banner -loglevel error -f lavfi -i sine=frequency=660:duration=60 "$work/long.wav"
ffmpeg -hide_banner -loglevel error -listen 1 -timeout 30 -i "rtmp://127.0.0.1:$port/live/e2e-key" -c copy -f flv "$work/out.flv" &
server=$!
sleep 1
"$bin" start --no-autostart --preset low --image "$work/red.png" --caption "hello" "rtmp://127.0.0.1:$port/live/e2e-key"
"$bin" play "$work/short.wav" "$work/long.wav"
sleep 5
"$bin" image "$work/blue.png"
"$bin" caption "second line"
"$bin" skip
sleep 6
"$bin" status
"$bin" status --json > "$work/status.json"
"$bin" stop
wait "$server" || true
"$bin" logs -n 200 > "$work/log"
cat "$work/log"
fail() { echo "$1"; exit 1; }
if grep -q e2e-key "$work/log" "$work/status.json"; then fail "the stream key appeared in the log or status"; fi
grep -q "playing short.wav" "$work/log" || fail "short.wav was not played"
grep -q "skipped long.wav" "$work/log" || fail "long.wav was not skipped"
grep -q "showing blue.png" "$work/log" || fail "the picture did not change"
if "$bin" status > /dev/null; then fail "status says running after stop"; else [ $? -eq 3 ] || fail "status after stop should exit 3"; fi
video=$(ffprobe -v error -count_packets -select_streams v:0 -show_entries stream=codec_name,nb_read_packets -of csv=p=0 "$work/out.flv")
audio=$(ffprobe -v error -count_packets -select_streams a:0 -show_entries stream=codec_name,nb_read_packets -of csv=p=0 "$work/out.flv")
echo "received: video $video, audio $audio"
case "$video" in h264,*) ;; *) fail "no H.264 arrived" ;; esac
case "$audio" in aac,*) ;; *) fail "no AAC arrived" ;; esac
[ "${video#h264,}" -ge 240 ] || fail "too few video frames: the stream stalled"
echo ok
