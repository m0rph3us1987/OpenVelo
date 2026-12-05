#!/bin/bash
# OpenVelo agent-cli entrypoint.
#
# - AGENT_SERVE=true (image default): runs in server mode (WebSocket on
#   $AGENT_PORT), accepts one handshake, runs one job.Job, publishes
#   `finish` and exits.
# - AGENT_SERVE=false: CLI mode (REPL or `-p`).
#
# When JOB_KIND=tester, the X / AT-SPI / x11vnc stack is started
# BEFORE execing the agent-cli binary so the tester subagent has a
# desktop to drive. agent-cli itself starts the controller and
# playwright MCP servers (stdio, /etc/agent/mcp_servers.tester.json). Agent jobs skip that
# step entirely and exec immediately (the previous behaviour).
#
# This script is bash (not /bin/sh = dash on Debian) because it uses
# bash arrays and the ${VAR%%PAT} parameter expansion that dash
# does not support in the same way.

set -u

DATA_DIR="${AGENT_DATA_DIR:-/data}"
WORKDIR="${AGENT_WORKDIR:-/repo}"
# The project volume replaces /data at runtime, so the cache directories have
# to be recreated here (they hold the toolchain and build caches).
mkdir -p "$DATA_DIR" "$WORKDIR" \
    "${CARGO_HOME:-$DATA_DIR/cargo}" "${RUSTUP_HOME:-$DATA_DIR/rustup}" \
    "${CARGO_TARGET_DIR:-$DATA_DIR/target}" "${npm_config_cache:-$DATA_DIR/npm-cache}" \
    "${PIP_CACHE_DIR:-$DATA_DIR/pip-cache}"

start_tester_stack() {
    # Mirror components/tester/entrypoint.sh: dbus, Xvfb, openbox, AT-SPI
    # bus, xdg-desktop-portal(-gtk), x11vnc. Skip missing binaries with a
    # warning so the container still comes up. The exports reach agent-cli,
    # so its MCP servers and bash_execute inherit them.
    mkdir -p /work/scratch/logs /work/tmp /tmp/tester-shots /run/user/0
    chmod 700 /run/user/0
    export DISPLAY="${DISPLAY:-:99}"
    export XDG_RUNTIME_DIR=/run/user/0
    # XDG_CURRENT_DESKTOP + GTK_USE_PORTAL steer toolkits (Avalonia, GTK)
    # to the xdg-desktop-portal file chooser, which is in the AT-SPI tree
    # (the controller's elements() sees it).
    export XDG_CURRENT_DESKTOP=GNOME GTK_USE_PORTAL=1
    export AT_SPI_BUS="unix:path=/run/user/0/at-spi/bus"
    export AT_SPI_BUS_ADDRESS="$AT_SPI_BUS"

    if [ -x "$(command -v dbus-launch)" ]; then
        eval "$(dbus-launch --sh-syntax 2>/dev/null || true)"
        export DBUS_SESSION_BUS_ADDRESS DBUS_SESSION_BUS_PID
    fi

    if [ -x "$(command -v Xvfb)" ]; then
        DISPLAY="${DISPLAY:-:99}" SCREEN_W="${SCREEN_W:-1280}" \
        SCREEN_H="${SCREEN_H:-1024}" SCREEN_DEPTH="${SCREEN_DEPTH:-24}" \
            Xvfb "$DISPLAY" -screen 0 "${SCREEN_W}x${SCREEN_H}x${SCREEN_DEPTH}" \
                  -nolisten tcp -ac &
        XVFB_PID=$!
        # Wait for the X socket (10s budget).
        i=0
        X_NUM=$(echo "${DISPLAY#:}" | cut -d. -f1)
        while [ ! -e "/tmp/.X11-unix/X${X_NUM}" ] && [ $i -lt 100 ]; do
            sleep 0.1; i=$((i+1))
        done
        if [ -e "/tmp/.X11-unix/X${X_NUM}" ]; then
            [ -x "$(command -v xsetroot)" ] && xsetroot -cursor_name left_ptr
        else
            echo "[entrypoint] Xvfb did not become ready" >&2
        fi
    fi

    if [ -x "$(command -v openbox)" ]; then
        # Maximize every window except dialogs (legacy tester).
        mkdir -p /root/.config/openbox
        if [ -f /etc/xdg/openbox/rc.xml ]; then
            cp /etc/xdg/openbox/rc.xml /root/.config/openbox/rc.xml
            sed -i 's|<applications>|<applications>\n  <application type="dialog">\n    <maximized>no</maximized>\n  </application>\n  <application class="*">\n    <maximized>yes</maximized>\n  </application>|' /root/.config/openbox/rc.xml
        fi
        openbox &
    fi

    # Apps started via /app/mcp/run.sh source this (legacy tester layout).
    mkdir -p /etc/profile.d
    cat > /etc/profile.d/openvelo-tester.sh <<PROFILE
export DISPLAY="$DISPLAY"
export DBUS_SESSION_BUS_ADDRESS="${DBUS_SESSION_BUS_ADDRESS:-}"
export AT_SPI_BUS="$AT_SPI_BUS"
export AT_SPI_BUS_ADDRESS="$AT_SPI_BUS_ADDRESS"
export XDG_RUNTIME_DIR="$XDG_RUNTIME_DIR"
export XDG_CURRENT_DESKTOP="$XDG_CURRENT_DESKTOP"
export GTK_USE_PORTAL="$GTK_USE_PORTAL"
PROFILE
    chmod 644 /etc/profile.d/openvelo-tester.sh
    if [ -x "$(command -v at-spi-bus-launcher)" ]; then
        at-spi-bus-launcher --launch-immediately &
    fi
    if [ -x /usr/libexec/xdg-desktop-portal ]; then
        /usr/libexec/xdg-desktop-portal &
        [ -x /usr/libexec/xdg-desktop-portal-gtk ] && /usr/libexec/xdg-desktop-portal-gtk &
    fi

    if [ -x "$(command -v x11vnc)" ]; then
        VNC_VIEW_ONLY="${VNC_VIEW_ONLY:-true}"
        VNC_ARGS=("-display" "${DISPLAY:-:99}" "-rfbport" "${PORT_VNC:-5900}" \
                  "-nopw" "-forever" "-shared" "-cursor" "most" \
                  "-nocursorshape" "-noxdamage")
        if [ "$VNC_VIEW_ONLY" = "true" ]; then
            VNC_ARGS+=("-viewonly")
        fi
        x11vnc "${VNC_ARGS[@]}" &
    fi
}

# JOB_KIND accepts both `tester` (legacy tester image) and `tester2`
# (the orchestrator's internal alias for the agent2 image running the
# tester pipeline). AGENT_PIPELINE=tester is the explicit override.
if [ "${JOB_KIND:-}" = "tester" ] || [ "${JOB_KIND:-}" = "tester2" ] || [ "${AGENT_PIPELINE:-}" = "tester" ]; then
    start_tester_stack
fi

exec /usr/local/bin/agent-cli "$@"
