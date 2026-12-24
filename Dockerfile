# syntax=docker/dockerfile:1

# One build stage compiles every binary; each final stage ships just one.
ARG GO_VERSION=1.27

FROM golang:${GO_VERSION}-alpine AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

# distroless/static has no shell or package manager, and runs as a non-root user.
FROM gcr.io/distroless/static-debian12:nonroot AS backend
COPY --from=build /out/backend /usr/local/bin/backend
EXPOSE 8081
ENTRYPOINT ["/usr/local/bin/backend"]

FROM gcr.io/distroless/static-debian12:nonroot AS migrate
COPY --from=build /out/migrate /usr/local/bin/migrate
ENTRYPOINT ["/usr/local/bin/migrate"]

FROM gcr.io/distroless/static-debian12:nonroot AS gateway
COPY --from=build /out/gateway /usr/local/bin/gateway
EXPOSE 8080 9090
ENTRYPOINT ["/usr/local/bin/gateway"]

# Only for benchmarks.
FROM gcr.io/distroless/static-debian12:nonroot AS loadgen
COPY --from=build /out/loadgen /usr/local/bin/loadgen
ENTRYPOINT ["/usr/local/bin/loadgen"]

FROM gcr.io/distroless/static-debian12:nonroot AS delay
COPY --from=build /out/delay /usr/local/bin/delay
ENTRYPOINT ["/usr/local/bin/delay"]
