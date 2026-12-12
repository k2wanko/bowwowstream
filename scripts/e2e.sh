#!/bin/sh
# Streams a test card for a few seconds to ffmpeg listening as an RTMP server, and checks what arrived.
# usage: sh scripts/e2e.sh [path/to/bowwowstream]
set -eu
bin=${1:-bowwowstream}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
port=19350
ffmpeg -hide_banner -loglevel error -listen 1 -timeout 30 -i "rtmp://127.0.0.1:$port/live/e2e-key" -c copy -f flv "$work/out.flv" &
server=$!
sleep 1
"$bin" stream --test-pattern --preset low --duration 6s --stats 2s "rtmp://127.0.0.1:$port/live/e2e-key" 2> "$work/log" || {
    cat "$work/log"; exit 1; }
cat "$work/log"
wait "$server" || true
if grep -q e2e-key "$work/log"; then echo "the stream key appeared in the log"; exit 1; fi
video=$(ffprobe -v error -count_packets -select_streams v:0 -show_entries stream=codec_name,nb_read_packets -of csv=p=0 "$work/out.flv")
audio=$(ffprobe -v error -count_packets -select_streams a:0 -show_entries stream=codec_name,nb_read_packets -of csv=p=0 "$work/out.flv")
echo "received: video $video, audio $audio"
case "$video" in h264,*) ;; *) echo "no H.264 arrived"; exit 1 ;; esac
case "$audio" in aac,*) ;; *) echo "no AAC arrived"; exit 1 ;; esac
[ "${video#h264,}" -ge 120 ] || { echo "too few video frames"; exit 1; }
echo ok
