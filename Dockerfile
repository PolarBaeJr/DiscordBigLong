# DuckDB needs cgo, so build on glibc and run on a matching slim image.
FROM golang:1.27-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=1 go build -trimpath -o /out/discord-bot ./cmd/discord-bot

FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates tzdata \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=build /out/discord-bot /app/bin/discord-bot
# The bot reads its persona and profile from the working directory.
COPY systemPrompt.md system18Prompt.md filterSystemPrompt.md replyStylePrompt.md bot-profile config.json ./
CMD ["/app/bin/discord-bot", "run"]
