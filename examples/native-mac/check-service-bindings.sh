#!/bin/sh
set -eu

first_port=${FIRST_URL##*:}
second_port=${SECOND_URL##*:}
test "$first_port" != 4242
test "$second_port" != 4242
test "$first_port" != "$second_port"

first=$(curl -fsS --max-time 15 "$FIRST_URL/")
second=$(curl -fsS --max-time 15 "$SECOND_URL/")
test "$first" = first
test "$second" = second
printf '%s -> %s\n' "$FIRST_URL" "$first" "$SECOND_URL" "$second"
