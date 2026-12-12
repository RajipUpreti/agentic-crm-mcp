# syntax=docker/dockerfile:1

FROM golang:1.27.4 AS dev-base

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    git \
    postgresql-client \
    && rm -rf /var/lib/apt/lists/*

# Pinned Phase 1 toolchain versions (per AGENTS.md)
RUN go install github.com/a-h/templ/cmd/templ@v0.3.1118 \
    && go install github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 \
    && go install github.com/pressly/goose/v3/cmd/goose@v3.30.1 \
    && go install github.com/riverqueue/river/cmd/river@v0.51.1

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

FROM dev-base AS dev

RUN go install github.com/air-verse/air@v1.67.5

COPY . .

FROM dev-base AS builder

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/mandala ./cmd/mandala

FROM gcr.io/distroless/static-debian13:nonroot AS prod

COPY --from=builder /out/mandala /mandala

USER nonroot:nonroot
ENTRYPOINT ["/mandala"]
CMD ["serve"]
