#!/bin/sh
# Runs the background stream against ffmpeg acting as an RTMP server: starts it, swaps the picture and the
# caption, plays two sounds and skips one, switches to an avatar with background music, speaks by priority,
# through HTTP and the inbox, interrupts and goes back to idle, stops it, and checks what arrived.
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
mkdir "$work/pack"
ffmpeg -hide_banner -loglevel error -f lavfi -i "color=c=0x00b140:s=320x240:d=1:r=30" -vf "drawbox=x=140:y=40:w=40:h=60:color=white:t=fill" -pix_fmt yuv420p "$work/pack/idle.mp4"
ffmpeg -hide_banner -loglevel error -f lavfi -i "color=c=0x00b140:s=320x240:d=1:r=30" -vf "drawbox=x=150:y=50:w=40:h=60:color=yellow:t=fill" -pix_fmt yuv420p "$work/pack/talk.mp4"
for i in 0 1 2; do
  ffmpeg -hide_banner -loglevel error -f lavfi -i "color=c=red:s=20x10,format=rgba" -vf "geq=r='r(X,Y)':g='g(X,Y)':b='b(X,Y)':a='if(lte(abs(Y-5),$i*2),255,0)'" -frames:v 1 "$work/pack/m$i.png"
done
echo '{"idle":"idle.mp4","talk":"talk.mp4","mouth":{"x":150,"y":80,"frames":["m0.png","m1.png","m2.png"]}}' > "$work/pack/avatar.json"
ffmpeg -hide_banner -loglevel error -f lavfi -i "aevalsrc='0.5*sin(2*PI*300*t)*(0.5+0.5*sin(2*PI*3*t))':d=2:s=48000" "$work/line.wav"
ffmpeg -hide_banner -loglevel error -f lavfi -i sine=frequency=220:duration=4 "$work/bgm.wav"
ffmpeg -hide_banner -loglevel error -listen 1 -timeout 30 -i "rtmp://127.0.0.1:$port/live/e2e-key" -c copy -f flv "$work/out.flv" &
server=$!
sleep 1
"$bin" start --no-autostart --preset low --http 127.0.0.1:19352 --image "$work/red.png" --caption "hello" "rtmp://127.0.0.1:$port/live/e2e-key"
"$bin" play "$work/short.wav" "$work/long.wav"
sleep 5
"$bin" image "$work/blue.png"
"$bin" caption "second line"
"$bin" skip
sleep 6
"$bin" avatar check "$work/pack"
"$bin" avatar "$work/pack"
"$bin" bgm "$work/bgm.wav" --volume 0.4
sleep 2
# Something is already playing, so the next two wait in the queue and the reply goes first.
"$bin" say "$work/line.wav" --caption "opener"
"$bin" say "$work/line.wav" --priority chat --caption "small talk"
"$bin" say "$work/line.wav" --priority reply
sleep 7
curl -fsS -H 'Content-Type: application/json' -d "{\"file\":\"$work/line.wav\",\"priority\":\"comment\"}" http://127.0.0.1:19352/say
sleep 0.5
curl -fsS -H 'Content-Type: audio/wav' --data-binary "@$work/line.wav" 'http://127.0.0.1:19352/say?interrupt=1&name=urgent.wav'
sleep 3
cp "$work/line.wav" "$BOWWOW_HOME/inbox/reply/.in.wav" && mv "$BOWWOW_HOME/inbox/reply/.in.wav" "$BOWWOW_HOME/inbox/reply/in.wav"
sleep 1.5
"$bin" idle
sleep 2
curl -fsS http://127.0.0.1:19352/status > "$work/http-status.json"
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
grep -q "avatar pack ready" "$work/log" || fail "the avatar was not loaded"
grep -q "music bgm.wav" "$work/log" || fail "the music did not start"
grep -q "playing line.wav (reply)" "$work/log" || fail "the reply did not play"
[ "$(grep -n 'playing line.wav (reply)' "$work/log" | head -1 | cut -d: -f1)" -lt "$(grep -n 'playing line.wav (chat)' "$work/log" | head -1 | cut -d: -f1)" ] || fail "the reply should play before the small talk"
grep -q "interrupted line.wav for urgent.wav" "$work/log" || fail "the interruption did not cut in"
grep -q "inbox: queued in.wav (reply)" "$work/log" || fail "the inbox did not take the sound"
grep -q '"mode": "idle"' "$work/status.json" || fail "not back to idle"
grep -q '"avatar":"pack"' "$work/http-status.json" || fail "the HTTP status does not show the avatar"
if "$bin" status > /dev/null; then fail "status says running after stop"; else [ $? -eq 3 ] || fail "status after stop should exit 3"; fi
video=$(ffprobe -v error -count_packets -select_streams v:0 -show_entries stream=codec_name,nb_read_packets -of csv=p=0 "$work/out.flv")
audio=$(ffprobe -v error -count_packets -select_streams a:0 -show_entries stream=codec_name,nb_read_packets -of csv=p=0 "$work/out.flv")
echo "received: video $video, audio $audio"
case "$video" in h264,*) ;; *) fail "no H.264 arrived" ;; esac
case "$audio" in aac,*) ;; *) fail "no AAC arrived" ;; esac
[ "${video#h264,}" -ge 240 ] || fail "too few video frames: the stream stalled"
echo ok
