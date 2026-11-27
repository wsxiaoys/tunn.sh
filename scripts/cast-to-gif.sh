#!/bin/sh
# cast-to-gif.sh — render an asciicast to a GIF with the repo's standard options.
#
# usage: cast-to-gif.sh <cast> <gif> [speed]
set -eu

cast=${1:?usage: cast-to-gif.sh <cast> <gif> [speed]}
gif=${2:?usage: cast-to-gif.sh <cast> <gif> [speed]}
speed=${3:-1}
agg=${AGG:-agg}

exec "$agg" --font-size 16 --line-height 1.4 --theme github-dark \
	--idle-time-limit 1 --speed "$speed" "$cast" "$gif"
