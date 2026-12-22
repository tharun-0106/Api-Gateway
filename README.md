# api-gateway

A distributed API gateway in Go with per-plan quotas and usage metering. Several
gateways share each customer's quota through Redis, and usage is recorded in Postgres
for billing.

The point is not another reverse proxy. It is to measure how accurate quotas and
billing stay when gateways and Redis crash.

> **Status:** early. The repository has the clock, the settings loader, a demo
> backend and the local stack. The proxy, quotas and crash tests are not built yet.

## Requirements

- Go 1.26 or newer
- Docker with Compose v2
- GNU Make and a POSIX shell (Git Bash works on Windows)
- A C compiler for the race detector (`go test -race` needs cgo; on Windows use
  64-bit MinGW-w64)

## Quick start

```sh
make up     # build and start Redis, Postgres and three demo backends
make test   # all tests, with the race detector
make lint   # go vet and golangci-lint (installed into ./bin on first use)
make down   # stop everything; Postgres data is kept in a volume
```

Try a backend:

```sh
curl -H 'X-Request-ID: hello' http://127.0.0.1:8081/   # -> backend1
curl http://127.0.0.1:8081/received                    # -> {"backend":"backend1","requests":{"hello":1},...}
```

## Local stack

| Service | Host address | Notes |
| --- | --- | --- |
| Redis 7 | `127.0.0.1:6379` | No persistence: after a restart it starts empty |
| Postgres 16 | `127.0.0.1:5433` | Port 5433 avoids clashing with a local Postgres |
| backend1..3 | `127.0.0.1:8081`..`8083` | Demo servers that record every request ID they receive |

Host ports can be changed in `.env`; see `.env.example`.

### Demo backend

| Endpoint | What it does |
| --- | --- |
| `GET /healthz` | `200` while running |
| `GET /received` | JSON count of each `X-Request-ID` received; a count above 1 means a duplicate delivery |
| `DELETE /received` | Clears the record |
| anything else | Records the request ID and returns the backend's name |

## Configuration

The gateway reads environment variables and checks all of them at startup. It
reports every bad value at once and exits. Error messages never include secrets.
`.env.example` lists each setting with its default.

## Layout

```
cmd/gateway         gateway entry point
cmd/backend         demo backend entry point
internal/clock      clock interface with real and fake versions, so tests never sleep
internal/config     settings from environment variables
internal/demobackend
```
