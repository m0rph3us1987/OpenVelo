# ── agent2 session server (planning/verify runtime) ──────────────────────────
# Built from the `agent2` named build context (components/agent2), passed via
# `docker build --build-context agent2=../agent2` or compose additional_contexts.
FROM golang:1.24-bookworm AS agent2-build
WORKDIR /src
COPY --from=agent2 go.mod go.sum ./
RUN go mod download
COPY --from=agent2 . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/agent2 ./cmd/agent

FROM node:20-bookworm-slim

WORKDIR /app

# Upgrade npm
RUN npm install -g npm@10

# Build tools needed for native modules (better-sqlite3, node-pty)
RUN apt-get update && apt-get install -y \
    python3 \
    make \
    g++ \
    git \
    curl \
    fuse3 \
    && curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg | dd of=/usr/share/keyrings/githubcli-archive-keyring.gpg \
    && chmod go+r /usr/share/keyrings/githubcli-archive-keyring.gpg \
    && echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" > /etc/apt/sources.list.d/github-cli.list \
    && apt-get update && apt-get install -y gh \
    && rm -rf /var/lib/apt/lists/*

# agent2 session server used by the planning/verify stages.
COPY --from=agent2-build /out/agent2 /usr/local/bin/agent2

COPY package*.json ./
COPY .npmrc* ./
RUN npm ci

# Ship the gbfs binary at /gbfs/gbfs (staged by scripts/stage-gbfs.mjs).
COPY gbfs-binary /gbfs/gbfs
RUN chmod +x /gbfs/gbfs \
    && ln -s /gbfs/gbfs /usr/local/bin/gbfs

COPY . .

# Build Vite SPA
RUN npm run build

ENV NODE_ENV=production
ENV PORT=3000
ENV NODE_OPTIONS="--enable-source-maps"

EXPOSE 3000

CMD ["node_modules/.bin/tsx", "server.ts"]
