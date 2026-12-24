# api-gateway

A distributed API gateway in Go with per-plan quotas and usage metering.

**The problem.** Customers pay for a number of requests a month. Several gateways serve them,
so the gateways must agree on what is left, and every request must end up on the bill. That is
easy until a gateway crashes with counts still in memory, or Redis loses the shared count.

This project keeps the shared quota in Redis and the billing record in Postgres. Then it kills
gateways and Redis under load and **measures how far quotas and billing are off**. The errors
are not zero. They are bounded, explained and published here.

![A gateway is killed under load and the monthly quota still holds](docs/demo.gif)

This is `make demo`: three gateways share a customer's 300 requests, and one is killed on the way.
The customer gets no more than 300. A few requests are missing from the bill, because the dead
gateway had not written them to Postgres yet.

## Results

There are two ways to check quota. *Simple* runs a Redis script for every request. *Batch* lets
each gateway borrow up to 50 requests at a time and serve them from memory.

| | Simple | Batch |
| --- | ---: | ---: |
| Requests missing from the bill or billed wrongly, 20 crash runs | 1,775 of 114,127 (1.555%) | 1,928 of 121,639 (1.585%) |
| The same with clean stops only, 5 runs | 0 of 15,310 | 0 of 15,842 |
| Most requests over a monthly limit, one customer, crash runs | 39 | 58 |
| Most requests/s | 3,313 | 3,739 |
| Median latency at 1,300 requests/s, Redis close | 2.86 ms | 2.32 ms |
| Median latency at 1,300 requests/s, Redis 2 ms further away (simulated) | 6.02 ms | 2.39 ms |
| Redis calls per request, 30 customers | 1.000 | 0.111 |
| Redis calls per request, 1,000 quiet customers | 1.000 | 2.218 |

- **A crash loses about the last second of one gateway's billing.** The percentages are high
  because each run kills a gateway three times in about 40 s. With clean stops the bill is exact.
- **Batch mode cuts the median latency when Redis is further away.** The price is accuracy: it went
  further over limits after crashes, and by up to 37 requests even when gateways stopped cleanly
  but Redis was killed. With many quiet customers it also needs more Redis calls.
- **Never sending a request twice costs more than checking quotas.** It needs a new backend
  connection each time; reusing them would allow 5,826 requests/s instead of 3,313.

Measured on one laptop. The first three rows are from `make chaos RUNS=20 SEED=1`, the rest from
`make bench REPEATS=5 RATE=1300 WARM_UP=3s MEASURE=10s CRASH_RUNS=10`. Ranges, every run and more
setups are in [docs/RESULTS.md](docs/RESULTS.md).

## How it fits together

```mermaid
flowchart LR
    client[Clients] --> g1[Gateway 1] & g2[Gateway 2] & g3[Gateway 3]
    g1 & g2 & g3 <-->|live quota| redis[(Redis)]
    g1 & g2 & g3 -->|usage totals every 1 s| pg[(Postgres)]
    g1 & g2 & g3 --> b[Backends 1 to 3]
```

| Part | Job |
| --- | --- |
| Gateway | Checks API keys and limits, balances load, forwards, counts |
| Redis | Live quota, shared by all gateways. It may lose its data |
| Postgres | Customers, keys, plans and the permanent usage record |
| Backends | Demo servers that record every request they receive, to check the bill against |

## Run it

You need Docker with Compose 2.24.4 or newer, GNU Make, and a POSIX shell with curl (Git Bash
works on Windows).

```sh
git clone https://github.com/tharun-0106/Api-Gateway.git
cd Api-Gateway
make up     # start Redis, Postgres, 3 backends and 3 gateways
make demo   # kill a gateway under load and compare the limit, the backends and the bill
make down   # stop everything; Postgres data is kept in a volume
```

`make up` creates `.env` with a random `ADMIN_TOKEN`. All settings and ports are in there,
explained in [.env.example](.env.example).

To send a request yourself, create a customer and a key first:

```sh
TOKEN=$(grep '^ADMIN_TOKEN=' .env | cut -d= -f2-)
curl -H "Authorization: Bearer $TOKEN" -d '{"name":"Acme","plan":"pro"}' \
  http://127.0.0.1:9091/admin/customers                      # -> {"id":"<customer id>",...}
curl -X POST -H "Authorization: Bearer $TOKEN" \
  http://127.0.0.1:9091/admin/customers/<customer id>/keys   # -> {"key":"gwk_...",...}

curl -i -H 'X-API-Key: gwk_...' http://127.0.0.1:8090/       # gateways are on 8090 to 8092
curl -H "Authorization: Bearer $TOKEN" \
  http://127.0.0.1:9091/admin/customers/<customer id>/usage  # -> {"used":1,"limit":100000,...}
```

The plans are `free` (10 requests a minute, 1,000 a month), `pro` (100 and 100,000) and
`enterprise` (1,000 and 5,000,000). The admin API can also change a plan
(`PUT /admin/customers/{id}/plan`) and revoke a key (`POST /admin/keys/{id}/revoke`).
Prometheus metrics are at `/metrics` on the admin port.

## How it works

- **API keys** are random and stored only as a SHA-256 hash. The key is removed before a request
  is forwarded or logged.
- **Simple mode** (`QUOTA_MODE=simple`, the default) checks and takes quota in one Lua script,
  so two gateways can never both take a customer's last request.
- **Batch mode** (`QUOTA_MODE=batch`) borrows quota as a *lease*. A gateway reports its use every
  second. If it crashes, the lease expires and Redis gives back what was not reported, once. A
  gateway stops using a lease 2 s before Redis can expire it, even if it was paused.
- **Billing** uses cumulative totals, not increments, written to Postgres every second. Writing
  one twice, or late, changes nothing.
- **When Redis restarts** it is empty, and quotas are rebuilt from Postgres. While it is down,
  `QUOTA_ON_REDIS_DOWN` either refuses requests (`closed`) or allows and still bills them (`open`).
- **Load balancing** picks the healthy backend with the fewest active requests. A request is
  tried on a second backend only if the first connection never opened, so it cannot run twice.

## Tests and measurements

These also need Go 1.26 or newer, and a C compiler for the race detector (on Windows, 64-bit
MinGW-w64).

```sh
make test                 # all tests, with the race detector; needs `make up` first
make lint                 # go vet and golangci-lint
make chaos RUNS=1 OUT=    # a short crash test; RUNS=20 without OUT= writes docs/RESULTS.md
make bench                # the full benchmark, a little over an hour; writes docs/RESULTS.md
```

The crash tests compare every request that the backends received with the bill, and replay
Redis's writes to check each lease from outside. They also run three gateways that are broken on
purpose, and fail if the mistakes go unnoticed.

## Licence

[MIT](LICENSE)
