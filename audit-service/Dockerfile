# syntax=docker/dockerfile:1.7
FROM golang:1.27.3-alpine3.24 AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build -o main ./cmd/main.go

FROM chromedp/headless-shell:stable

RUN useradd --create-home --uid 10001 appuser

WORKDIR /app

COPY --from=builder --chown=appuser:appuser /app/main .

USER appuser

ENV PORT=8081
ENV CHROMIUM_PATH=/headless-shell/headless-shell
EXPOSE 8081

ENTRYPOINT []
CMD ["./main"]
