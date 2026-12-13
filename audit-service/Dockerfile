FROM golang:1.27.3-alpine3.24 AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -o main ./cmd/main.go

FROM alpine:3.24

RUN apk add --no-cache \
    chromium \
    udev \
    ttf-freefont \
    ca-certificates \
    wget \
    && adduser -D -u 10001 appuser

WORKDIR /app

COPY --from=builder --chown=appuser:appuser /app/main .

USER appuser

ENV PORT=8081
ENV CHROMIUM_PATH=/usr/bin/chromium-browser
EXPOSE 8081

CMD ["./main"]
