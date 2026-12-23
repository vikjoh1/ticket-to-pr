FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -o agentctl .

# The board only: it calls gh (PR status) and the selected agent (the Explain page). agentctl run runs on the host.
FROM node:24-trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends gh ca-certificates && rm -rf /var/lib/apt/lists/*
RUN npm install --global --no-fund --no-audit @openai/codex @anthropic-ai/claude-code @github/copilot
# The container runs as your host uid (BOARD_USER), so HOME must be writable by any uid.
RUN mkdir -m 1777 /home/board /home/board/.codex
ENV HOME=/home/board DISABLE_AUTOUPDATER=1
WORKDIR /app
COPY --from=build /src/agentctl ./
COPY board.html explain.html replay.html explain.schema.json config.toml ./
COPY prompts/explain.md ./prompts/
CMD ["/app/agentctl", "board"]
