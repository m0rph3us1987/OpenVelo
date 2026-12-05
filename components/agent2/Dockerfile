# ---- build stage: static single binary ----
FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/agent-cli ./cmd/agent \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/mcp-echo ./cmd/mcp-echo

FROM node:22-bookworm-slim AS node

# ---- runtime: coding toolbox, running as root ----
# Built as openvelo-agent2:linux (npm run docker-image-agent2-linux): one container per OpenVelo job. It listens on
# AGENT_PORT (3001) for the orchestrator's WebSocket and serves SSE at /events.
FROM debian:bookworm-slim

ENV DEBIAN_FRONTEND=noninteractive \
    LANG=C.UTF-8 \
    CI=true \
    AGENT_SERVE=true \
    AGENT_PORT=3001 \
    AGENT_WORKDIR=/repo \
    AGENT_STATE_DIR=/root/.agent_state \
    AGENT_DATA_DIR=/data \
    DOTNET_CLI_TELEMETRY_OPTOUT=1 \
    DOTNET_NOLOGO=1 \
    PATH=/data/cargo/bin:/usr/local/go/bin:/root/go/bin:/root/.local/bin:/root/.dotnet/tools:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

# Toolchain caches on the persistent per-project volume (/data). The build
# stays incremental between jobs and does not run on the gbfs/FUSE mount that
# carries the repository. BASH_ENV points at a file that every non-interactive
# bash in the container sources, so a project's setup script can adjust these
# locations (see components/agent2/docker/entrypoint.sh).
ENV CARGO_HOME=/data/cargo \
    RUSTUP_HOME=/data/rustup \
    CARGO_TARGET_DIR=/data/target \
    npm_config_cache=/data/npm-cache \
    PIP_CACHE_DIR=/data/pip-cache \
    BASH_ENV=/etc/agent/job-env.sh

# Development toolchain (same stacks as the OpenVelo TS agent image).
# The GUI/Playwright/controller-MCP stack (xvfb, openbox, at-spi, …) is
# installed here too: this image doubles as the OpenVelo tester when
# JOB_KIND=tester, so the agent-cli binary can drive the legacy
# `controller` MCP server and Playwright from inside the same image.
RUN apt-get update && apt-get install -y --no-install-recommends \
        bash coreutils ca-certificates curl wget git git-lfs jq tar zip unzip xz-utils bzip2 \
        build-essential cmake ninja-build pkg-config autoconf automake libtool gdb strace \
        ripgrep fd-find file less nano vim-tiny tree sqlite3 openssh-client rsync \
        procps psmisc lsof iproute2 iputils-ping net-tools dnsutils \
        python3 python3-dev python3-pip python3-venv pipx \
        libicu-dev tini fuse3 \
        # GUI / X / AT-SPI stack (tester mode)
        xvfb x11vnc xdotool imagemagick maim \
        dbus dbus-x11 at-spi2-core python3-pyatspi python3-gi gir1.2-gtk-3.0 \
        xdg-desktop-portal xdg-desktop-portal-gtk x11-xserver-utils \
        python3-tk gnome-screenshot openbox \
        libnss3 libgtk-3-0 libasound2 libxss1 libgbm1 libxshmfence1 \
        libxkbcommon0 libxcomposite1 libxdamage1 libxrandr2 chromium \
    && ln -s /usr/bin/fdfind /usr/local/bin/fd \
    && rm -rf /var/lib/apt/lists/*

# .NET 10 SDK.
RUN wget -q https://packages.microsoft.com/config/debian/12/packages-microsoft-prod.deb -O /tmp/packages-microsoft-prod.deb \
 && dpkg -i /tmp/packages-microsoft-prod.deb && rm /tmp/packages-microsoft-prod.deb \
 && apt-get update && apt-get install -y --no-install-recommends dotnet-sdk-10.0 \
 && rm -rf /var/lib/apt/lists/*

# Docker CLI + compose/buildx plugins. Only usable when the orchestrator
# mounts the host Docker socket (project setting "Allow Docker access").
# /usr/local/bin/docker is a wrapper that labels everything the agent
# creates so the orchestrator can clean it up after the job.
RUN install -m 0755 -d /etc/apt/keyrings \
 && curl -fsSL https://download.docker.com/linux/debian/gpg -o /etc/apt/keyrings/docker.asc \
 && chmod a+r /etc/apt/keyrings/docker.asc \
 && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian bookworm stable" > /etc/apt/sources.list.d/docker.list \
 && apt-get update && apt-get install -y --no-install-recommends docker-ce-cli docker-compose-plugin docker-buildx-plugin \
 && rm -rf /var/lib/apt/lists/*
COPY docker/docker-wrapper.sh /usr/local/bin/docker
RUN chmod 755 /usr/local/bin/docker

# Node.js 22 (+ npm/npx) from the official image; Debian's Node 18 is too old.
COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
 && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx \
 && node --version && npm --version

# Go toolchain.
COPY --from=build /usr/local/go /usr/local/go

# uv / uvx for Python-based MCP servers (e.g. `uvx mcp-server-fetch`).
COPY --from=ghcr.io/astral-sh/uv:latest /uv /uvx /usr/local/bin/

# Mounted repositories are owned by host users: allow git to work on them as root.
RUN git config --global user.email "openvelo-agent@openvelo.org" \
 && git config --global user.name "OpenVelo Agent" \
 && git config --global --add safe.directory '*'

# Playwright + Chromium for the tester's web flow. PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1
# keeps npm from re-fetching chromium when @playwright/mcp is installed; we use
# the system chromium via PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH.
ENV PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1 \
    PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=/usr/bin/chromium

# Wrap chromium/chrome so they boot without the "can't update / restore session"
# popups. Same trick the legacy tester image uses (see components/tester/Dockerfile).
RUN if [ -f /usr/bin/chromium ]; then \
         mv /usr/bin/chromium /usr/bin/chromium-real && \
         printf '#!/bin/bash\nexec /usr/bin/chromium-real --test-type --disable-infobars --disable-session-crashed-bubble "$@"\n' \
             > /usr/bin/chromium && chmod +x /usr/bin/chromium ; \
     fi \
 && if [ -f /usr/bin/google-chrome ]; then \
         mv /usr/bin/google-chrome /usr/bin/google-chrome-real && \
         printf '#!/bin/bash\nexec /usr/bin/google-chrome-real --test-type --disable-infobars --disable-session-crashed-bubble "$@"\n' \
             > /usr/bin/google-chrome && chmod +x /usr/bin/google-chrome ; \
     fi

# Install Playwright MCP server globally (playwright-mcp; the tester entry role's
# browser tools, configured in docker/mcp_servers.tester.json).
RUN npm install -g @playwright/mcp@latest

COPY docker/entrypoint.sh /usr/local/bin/agent-entrypoint
COPY docker/mcp_servers.json /etc/agent/mcp_servers.json
# Tester pipeline only (config.TesterMCPConfig): controller + playwright over stdio.
COPY docker/mcp_servers.tester.json /etc/agent/mcp_servers.tester.json
COPY PERSONALITY.md /etc/agent/PERSONALITY.md
COPY --from=build /out/agent-cli /out/mcp-echo /usr/local/bin/
# Ship the gbfs binary at /gbfs/gbfs (staged by scripts/stage-gbfs.mjs). In gbfs mode (the
# orchestrator binds /shared_repo) the job mounts a view of the staging branch at /repo; that
# needs fuse3 above and `--device /dev/fuse --cap-add SYS_ADMIN --security-opt apparmor:unconfined`.
COPY gbfs-binary /gbfs/gbfs
RUN chmod +x /gbfs/gbfs && ln -s /gbfs/gbfs /usr/local/bin/gbfs
RUN chmod +x /usr/local/bin/agent-entrypoint && mkdir -p /repo /root/.agent_state /data /data/cargo /data/rustup /data/target /data/npm-cache /data/pip-cache /etc/agent
# Sourced by every non-interactive bash in the container (BASH_ENV). It holds
# the resolved toolchain cache locations; a project's setup script may
# rewrite it before the build/test commands run.
RUN printf '%s\n' \
      '# Toolchain cache locations for this job (see BASH_ENV).' \
      'export CARGO_HOME="${CARGO_HOME:-/data/cargo}"' \
      'export RUSTUP_HOME="${RUSTUP_HOME:-/data/rustup}"' \
      'export CARGO_TARGET_DIR="${CARGO_TARGET_DIR:-/data/target}"' \
      'export npm_config_cache="${npm_config_cache:-/data/npm-cache}"' \
      'export PIP_CACHE_DIR="${PIP_CACHE_DIR:-/data/pip-cache}"' \
      > /etc/agent/job-env.sh
# Background-process helpers: run.sh, start.sh, and stop.sh in /app/mcp/ and /usr/local/bin/
COPY docker/mcp/run.sh docker/mcp/stop.sh /app/mcp/
RUN cp /app/mcp/run.sh /usr/local/bin/run.sh \
 && cp /app/mcp/stop.sh /usr/local/bin/stop.sh \
 && ln -sf /usr/local/bin/run.sh /usr/local/bin/start.sh \
 && ln -sf /app/mcp/run.sh /app/mcp/start.sh \
 && chmod 755 /usr/local/bin/run.sh /usr/local/bin/start.sh /usr/local/bin/stop.sh /app/mcp/run.sh /app/mcp/start.sh /app/mcp/stop.sh \
 && mkdir -p /story && chmod 777 /repo /story

# Tester-only: copy the controller MCP server (the Python tool the tester
# subagent drives the desktop with) and the legacy SKILLS knowledge base
# into the image. The agent2 image is the tester image too: when
# JOB_KIND=tester, the entrypoint starts dbus / Xvfb / openbox / at-spi /
# x11vnc first, then execs agent-cli, which spawns the controller (stdio).
# The host can still bind-mount /SKILLS to overlay project-specific
# skills; the entries baked in here stay available as a fallback.
COPY docker/mcp/mcp.py /app/mcp/mcp.py
COPY docker/mcp/atspi_local/ /app/mcp/atspi_local/
# The controller MCP server is the same code as the legacy tester's
# (components/tester/mcp/mcp.py). It needs pyautogui + python-xlib
# for screen/element control, and is pinned to the FastMCP v1 API
# (`mcp` < 2.0; v2 removed TransportSecuritySettings).
RUN pip3 install --no-cache-dir --break-system-packages \
        'mcp>=1.26.0,<2' fastapi uvicorn pydantic httpx requests pillow pyautogui python-xlib python-dotenv && \
    mkdir -p /SKILLS /app/mcp/logs && \
    chmod -R a+rX /app/mcp /SKILLS
COPY docker/SKILLS/ /SKILLS/

# env defaults for the X stack (overridable per-project)
ENV DISPLAY=:99 \
    SCREEN_W=1280 \
    SCREEN_H=1024 \
    SCREEN_DEPTH=24 \
    PORT_VNC=5900 \
    CONTROLLER_PORT=8080 \
    MCP_TRANSPORT=streamable-http \
    MCP_HOST=0.0.0.0 \
    MCP_PORT=8765

USER root
WORKDIR /
EXPOSE 3001
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/agent-entrypoint"]
