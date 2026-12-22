#!/bin/sh
# edvabe-init — PID 1 for user sandbox containers.
#
# The real template builder rewrites every generated Dockerfile's CMD
# to ["/usr/local/bin/edvabe-init"], so this script is the container's
# long-lived foreground process. Its job:
#
#   1. Launch envd in the background — the reverse proxy talks to it.
#   2. If EDVABE_START_CMD is set, launch the user's template startCmd
#      alongside envd (fire-and-forget; supervision is deliberately
#      dumb — if the user command dies envd stays up, and if envd
#      dies the container exits and the sandbox manager notices).
#      As in E2B it runs as the template's last USER, which the builder
#      bakes into the image as EDVABE_START_USER. Without one it runs as
#      root, as the template's build steps did.
#   3. wait on envd so the container stays alive as long as envd does.
#
# EDVABE_READY_CMD is not used here — the sandbox manager runs it
# through envd's process RPC after InitAgent succeeds. The variable is
# still plumbed into the container's env for diagnostics.

set -e

/usr/local/bin/envd --isnotfc &
ENVD_PID=$!

if [ -n "$EDVABE_START_CMD" ]; then
    START_USER="${EDVABE_START_USER%%:*}"
    if [ "${START_USER:-root}" = root ]; then
        sh -c "$EDVABE_START_CMD" &
    else
        # Docker's default for root; a HOME the template set is kept.
        if [ "$HOME" = /root ]; then
            HOME=$(getent passwd "$START_USER" | cut -d: -f6)
        fi
        # Not su: on Ubuntu its PAM session replaces the template's PATH.
        HOME="$HOME" USER="$(id -un "$START_USER")" LOGNAME="$(id -un "$START_USER")" \
            setpriv --reuid "$(id -u "$START_USER")" --regid "$(id -g "$START_USER")" --init-groups \
            sh -c "$EDVABE_START_CMD" &
    fi
fi

wait "$ENVD_PID"
