#!/bin/sh
# whisper-server leaves the audio in /tmp when a conversion fails. Delete old
# files there. No "set -e": a failed find must not stop the server.
while :; do
  find /tmp -maxdepth 1 -type f -mmin +3 -delete
  sleep 60
done &

exec whisper-server --host 0.0.0.0 --convert --tmp-dir /tmp -l auto -t 4 \
  --vad --vad-model /models/ggml-silero-v6.2.0.bin \
  -m /models/ggml-large-v3-turbo-q8_0.bin
