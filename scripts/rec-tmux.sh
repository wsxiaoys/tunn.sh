#!/bin/sh
# rec-tmux.sh — record an attached tmux session to an asciicast.
#
# Attaches to an existing tmux session inside asciinema and records it to
# <cast>. Create the session first and size it to match <cols>x<rows>; detach
# the client (tmux detach-client) to finish the recording.
#
# usage: rec-tmux.sh <session> <cast> [cols] [rows]
set -eu

session=${1:?usage: rec-tmux.sh <session> <cast> [cols] [rows]}
cast=${2:?usage: rec-tmux.sh <session> <cast> [cols] [rows]}
cols=${3:-200}
rows=${4:-40}
asciinema=${ASCIINEMA:-asciinema}

exec "$asciinema" rec -q --overwrite --cols "$cols" --rows "$rows" -i 1 \
	-t "$session" -c "tmux attach -t $session" "$cast"
