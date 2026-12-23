# Results

<!-- crash tests: written by make chaos, do not edit -->
## Crash tests

```sh
make chaos RUNS=20 SEED=1
```

- 2026-12-23 15:28 UTC, commit f7ca201, took 25m20s
- windows/amd64, 8 CPU threads, Docker 29.1.3 with 8 CPUs and 8193212416 bytes of memory; go1.27.4
- Three gateways with the default settings from `.env.example`, and `QUOTA_ON_REDIS_DOWN=closed`.
  Up to 100 requests/s per gateway, from 32 clients each.
- *Crash* runs kill two gateways and Redis, and pause Redis and Postgres for a few seconds. Then
  they pause Redis (odd seeds) or one gateway (even seeds) for 12 s, longer than a lease lasts,
  and kill a gateway at the end.
- *Clean* runs only stop gateways properly, while Redis is killed and paused and Postgres is
  paused twice.
- A seed fixes the faults, their times and the traffic. It does not fix how processes
  interleave, so a repeated run gives slightly different numbers.

### Totals

| Mode | Runs | Requests served | Not recorded, or recorded wrongly | Most in one run | Oldest lost request, before the kill | Customers who ran out | Most over a limit | Failed runs |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| simple, crash | 20 | 102783 | 1560 (1.518%) | 164 | 1.76 s | 49 of 60 | 32 | 0 |
| simple, clean | 5 | 12967 | 0 (0.000%) | 0 | - | 13 of 15 | 0 | 0 |
| batch, crash | 20 | 111384 | 2043 (1.834%) | 257 | 3.94 s | 55 of 60 | 72 | 0 |
| batch, clean | 5 | 13292 | 0 (0.000%) | 0 | - | 13 of 15 | 0 | 0 |

### Checks

| Check | Failed in |
| --- | --- |
| Billing error within its bound | no run |
| Requests over the limit within their bound | no run |
| Nothing granted at or above the limit | no run |
| Leased quota matches the live leases | no run |
| No request served from a lost lease | no run |
| No leases left at the end | no run |
| No request delivered twice | no run |
| The replay matches Redis | no run |

4171 leases were seen being granted. 29 more were granted just after Redis restarted, before
the runner was connected again, so whether there was quota left for those was not checked.

Leases assume that Redis's clock gains less than 2 s in 10 s. The most seen was 1.42 s, and 0 runs
were beyond the assumption.

### Broken on purpose

The same checks on gateways with a mistake in them. Each has up to three runs to be noticed.

| Mistake | Runs | Noticed by the check meant for it | Also failed |
| --- | --- | --- | --- |
| Sends increments to Postgres instead of cumulative totals | 1 (simple, clean) | yes: billing error within its bound (10) | - |
| Ignores the local deadline of a lease | 1 (batch, crash) | yes: no request served from a lost lease (27) | - |
| Reclaims an expired lease without deleting it | 1 (batch, crash) | yes: leased quota matches the live leases (155) | - |

### Every run

*Bound* is the most that the design allows, given what happened in that run. *Over* is for the
customer who got the most above the monthly limit. *Ran out* counts the customers who were
refused because their quota was used up, of the 3 whose limit is low enough.

| Mode | Kind | Seed | Sent | Served | Recorded | Billing error | Bound | Ran out | Over | Bound | Leases left | Faults |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| simple | crash | 1 | 11016 | 2647 | 2617 | 30 | 89 | 1 | 0 | 0 | 0 | pause redis, kill gateway1, pause postgres, kill gateway2, kill redis, pause redis, kill gateway1 |
| simple | crash | 2 | 10739 | 5163 | 5108 | 55 | 188 | 3 | 13 | 19 | 0 | kill gateway1, pause redis, kill gateway2, kill redis, pause postgres, pause gateway2, kill gateway1 |
| simple | crash | 3 | 11081 | 3806 | 3642 | 164 | 830 | 1 | 9 | 9 | 0 | kill gateway1, pause postgres, kill gateway3, pause redis, kill redis, pause redis, kill gateway2 |
| simple | crash | 4 | 10691 | 5330 | 5297 | 33 | 53 | 3 | 0 | 5 | 0 | kill redis, kill gateway2, pause postgres, kill gateway1, pause redis, pause gateway1, kill gateway3 |
| simple | crash | 5 | 12066 | 4601 | 4500 | 101 | 344 | 2 | 11 | 88 | 0 | kill gateway1, kill redis, pause postgres, kill gateway3, pause redis, pause redis, kill gateway2 |
| simple | crash | 6 | 10707 | 6059 | 6003 | 56 | 505 | 3 | 6 | 19 | 0 | pause postgres, kill gateway1, pause redis, kill redis, kill gateway2, pause gateway1, kill gateway3 |
| simple | crash | 7 | 11612 | 4814 | 4670 | 144 | 362 | 2 | 6 | 53 | 0 | pause redis, kill redis, pause postgres, kill gateway3, kill gateway1, pause redis, kill gateway1 |
| simple | crash | 8 | 11085 | 6179 | 6048 | 131 | 441 | 3 | 32 | 99 | 0 | kill gateway2, pause postgres, kill gateway1, pause redis, kill redis, pause gateway1, kill gateway3 |
| simple | crash | 9 | 12070 | 4700 | 4665 | 35 | 144 | 2 | 0 | 13 | 0 | pause postgres, kill redis, pause redis, kill gateway3, kill gateway2, pause redis, kill gateway3 |
| simple | crash | 10 | 11119 | 5518 | 5487 | 31 | 71 | 3 | 0 | 4 | 0 | kill redis, pause postgres, pause redis, kill gateway3, kill gateway2, pause gateway2, kill gateway3 |
| simple | crash | 11 | 12104 | 4366 | 4300 | 66 | 250 | 2 | 11 | 172 | 0 | kill gateway3, kill gateway3, pause redis, pause postgres, kill redis, pause redis, kill gateway3 |
| simple | crash | 12 | 11279 | 5944 | 5792 | 152 | 365 | 3 | 12 | 76 | 0 | pause redis, kill gateway2, kill redis, kill gateway1, pause postgres, pause gateway3, kill gateway2 |
| simple | crash | 13 | 11087 | 4216 | 4189 | 29 | 181 | 2 | 0 | 21 | 0 | pause postgres, kill redis, pause redis, kill gateway1, kill gateway1, pause redis, kill gateway1 |
| simple | crash | 14 | 10715 | 6004 | 5938 | 66 | 338 | 3 | 10 | 214 | 0 | kill gateway2, pause postgres, pause redis, kill redis, kill gateway2, pause gateway3, kill gateway2 |
| simple | crash | 15 | 11569 | 4486 | 4355 | 131 | 286 | 2 | 21 | 87 | 0 | kill gateway3, kill gateway3, kill redis, pause redis, pause postgres, pause redis, kill gateway2 |
| simple | crash | 16 | 11101 | 6143 | 6107 | 36 | 478 | 3 | 9 | 56 | 0 | pause postgres, kill gateway2, pause redis, kill gateway2, kill redis, pause gateway1, kill gateway3 |
| simple | crash | 17 | 12405 | 5407 | 5314 | 93 | 497 | 3 | 8 | 253 | 0 | pause postgres, kill gateway1, kill redis, pause redis, kill gateway1, pause redis, kill gateway3 |
| simple | crash | 18 | 11489 | 6522 | 6464 | 58 | 281 | 3 | 0 | 3 | 0 | pause redis, kill redis, pause postgres, kill gateway3, kill gateway3, pause gateway3, kill gateway2 |
| simple | crash | 19 | 11759 | 5101 | 4992 | 109 | 709 | 2 | 29 | 255 | 0 | pause redis, kill gateway3, pause postgres, kill gateway1, kill redis, pause redis, kill gateway1 |
| simple | crash | 20 | 10802 | 5777 | 5737 | 40 | 309 | 3 | 8 | 65 | 0 | kill gateway1, kill redis, kill gateway2, pause redis, pause postgres, pause gateway1, kill gateway2 |
| simple | clean | 1 | 7042 | 2878 | 2878 | 0 | 0 | 3 | 0 | 0 | 0 | pause redis, stop gateway1, pause postgres, stop gateway2, pause postgres, kill redis |
| simple | clean | 2 | 5415 | 2136 | 2136 | 0 | 0 | 2 | 0 | 0 | 0 | stop gateway1, pause redis, stop gateway2, kill redis, pause postgres, pause postgres |
| simple | clean | 3 | 6664 | 3170 | 3170 | 0 | 0 | 3 | 0 | 0 | 0 | stop gateway1, pause postgres, stop gateway3, pause postgres, pause redis, kill redis |
| simple | clean | 4 | 5648 | 2066 | 2066 | 0 | 0 | 2 | 0 | 7 | 0 | kill redis, pause postgres, stop gateway2, pause postgres, stop gateway1, pause redis |
| simple | clean | 5 | 5902 | 2717 | 2717 | 0 | 0 | 3 | 0 | 9 | 0 | stop gateway1, kill redis, pause postgres, stop gateway3, pause postgres, pause redis |
| batch | crash | 1 | 11713 | 5142 | 5059 | 83 | 326 | 3 | 14 | 242 | 0 | pause redis, kill gateway1, pause postgres, kill gateway2, kill redis, pause redis, kill gateway1 |
| batch | crash | 2 | 11048 | 5956 | 5937 | 19 | 255 | 3 | 2 | 150 | 0 | kill gateway1, pause redis, kill gateway2, kill redis, pause postgres, pause gateway2, kill gateway1 |
| batch | crash | 3 | 11731 | 5256 | 5148 | 108 | 326 | 3 | 44 | 362 | 0 | kill gateway1, pause postgres, kill gateway3, pause redis, kill redis, pause redis, kill gateway2 |
| batch | crash | 4 | 11278 | 6236 | 6001 | 235 | 499 | 3 | 42 | 343 | 0 | kill redis, kill gateway2, pause postgres, kill gateway1, pause redis, pause gateway1, kill gateway3 |
| batch | crash | 5 | 11680 | 5272 | 5168 | 104 | 504 | 3 | 44 | 328 | 0 | kill gateway1, kill redis, pause postgres, kill gateway3, pause redis, pause redis, kill gateway2 |
| batch | crash | 6 | 11376 | 6391 | 6331 | 60 | 564 | 3 | 20 | 204 | 0 | pause postgres, kill gateway1, pause redis, kill redis, kill gateway2, pause gateway1, kill gateway3 |
| batch | crash | 7 | 11523 | 5572 | 5466 | 106 | 491 | 3 | 68 | 413 | 0 | pause redis, kill redis, pause postgres, kill gateway3, kill gateway1, pause redis, kill gateway1 |
| batch | crash | 8 | 11669 | 6510 | 6399 | 111 | 459 | 3 | 32 | 237 | 0 | kill gateway2, pause postgres, kill gateway1, pause redis, kill redis, pause gateway1, kill gateway3 |
| batch | crash | 9 | 12052 | 5513 | 5469 | 44 | 88 | 2 | 23 | 375 | 0 | pause postgres, kill redis, pause redis, kill gateway3, kill gateway2, pause redis, kill gateway3 |
| batch | crash | 10 | 11447 | 5802 | 5794 | 8 | 167 | 3 | 8 | 268 | 0 | kill redis, pause postgres, pause redis, kill gateway3, kill gateway2, pause gateway2, kill gateway3 |
| batch | crash | 11 | 11315 | 4515 | 4413 | 102 | 239 | 3 | 72 | 441 | 0 | kill gateway3, kill gateway3, pause redis, pause postgres, kill redis, pause redis, kill gateway3 |
| batch | crash | 12 | 10931 | 6043 | 5924 | 125 | 339 | 3 | 45 | 263 | 0 | pause redis, kill gateway2, kill redis, kill gateway1, pause postgres, pause gateway3, kill gateway2 |
| batch | crash | 13 | 12078 | 5250 | 5228 | 22 | 159 | 3 | 0 | 278 | 0 | pause postgres, kill redis, pause redis, kill gateway1, kill gateway1, pause redis, kill gateway1 |
| batch | crash | 14 | 10906 | 5640 | 5587 | 57 | 344 | 3 | 24 | 413 | 0 | kill gateway2, pause postgres, pause redis, kill redis, kill gateway2, pause gateway3, kill gateway2 |
| batch | crash | 15 | 11398 | 4869 | 4764 | 105 | 253 | 2 | 19 | 191 | 0 | kill gateway3, kill gateway3, kill redis, pause redis, pause postgres, pause redis, kill gateway2 |
| batch | crash | 16 | 11942 | 6240 | 5983 | 257 | 463 | 3 | 55 | 306 | 0 | pause postgres, kill gateway2, pause redis, kill gateway2, kill redis, pause gateway1, kill gateway3 |
| batch | crash | 17 | 11568 | 4814 | 4664 | 150 | 558 | 2 | 38 | 492 | 0 | pause postgres, kill gateway1, kill redis, pause redis, kill gateway1, pause redis, kill gateway3 |
| batch | crash | 18 | 11411 | 5911 | 5710 | 201 | 448 | 3 | 53 | 436 | 0 | pause redis, kill redis, pause postgres, kill gateway3, kill gateway3, pause gateway3, kill gateway2 |
| batch | crash | 19 | 11438 | 4482 | 4427 | 55 | 594 | 1 | 29 | 319 | 0 | pause redis, kill gateway3, pause postgres, kill gateway1, kill redis, pause redis, kill gateway1 |
| batch | crash | 20 | 11942 | 5970 | 5879 | 91 | 281 | 3 | 26 | 278 | 0 | kill gateway1, kill redis, kill gateway2, pause redis, pause postgres, pause gateway1, kill gateway2 |
| batch | clean | 1 | 7996 | 2758 | 2758 | 0 | 0 | 3 | 0 | 7 | 0 | pause redis, stop gateway1, pause postgres, stop gateway2, pause postgres, kill redis |
| batch | clean | 2 | 5910 | 2320 | 2320 | 0 | 0 | 2 | 0 | 0 | 0 | stop gateway1, pause redis, stop gateway2, kill redis, pause postgres, pause postgres |
| batch | clean | 3 | 6996 | 3300 | 3300 | 0 | 0 | 3 | 0 | 0 | 0 | stop gateway1, pause postgres, stop gateway3, pause postgres, pause redis, kill redis |
| batch | clean | 4 | 6524 | 2482 | 2482 | 0 | 0 | 3 | 0 | 117 | 0 | kill redis, pause postgres, stop gateway2, pause postgres, stop gateway1, pause redis |
| batch | clean | 5 | 5335 | 2432 | 2432 | 0 | 0 | 2 | 0 | 77 | 0 | stop gateway1, kill redis, pause postgres, stop gateway3, pause postgres, pause redis |
<!-- end of crash tests -->

<!-- benchmarks: written by make bench, do not edit -->
## Benchmarks

```sh
make bench REPEATS=5 RATE=1300 WARM_UP=3s MEASURE=10s CRASH_RUNS=10
```

- 2026-12-23 19:36 UTC, commit 35910ca, took 1h6m38s
- 11th Gen Intel(R) Core(TM) i5-11320H @ 3.20GHz, windows/amd64, 8 CPU threads, Docker 29.1.3 with 8 CPUs and 8193212416 bytes of memory; go1.27.4
- Everything runs on that one machine, the load generator included. It is a container beside
  the gateways, so Docker's port forwarding is not measured.
- Three gateways with the default settings from `.env.example`, except that each may only run
  Go code on one CPU at a time (`GOMAXPROCS=1`). 30 customers share the traffic, unless a table
  says otherwise.
- The gateways write their access log, but Docker throws it away. Storing a line per request takes
  Docker so much CPU time that it would disturb what is measured.
- *Busy*: 96 clients that each send their next request once the last is answered. This shows the
  most that the setup can do. The gateways then used 2.06 to 2.34 CPUs together.
- p50 and p99 are from a *fixed rate* of 1300 requests/s, at random moments that are the same for
  every setup. They count from when a request was due, so waiting behind a stall is included, and
  so is the generator's own delay (99% of the requests were sent within 5.78 ms, in the worst run).
- 3s of warm-up, then 10s measured. Each number is the median of 5, with the lowest and highest.
  The setups took turns, with new gateways and an empty Redis each time.
- In every measurement all requests were answered with 200, reached a backend exactly once, and
  were billed exactly (if there was a gateway).
- A Redis call is one script. It is counted by Redis, and includes reports and heartbeats. Without
  added delay, a round trip from the generator to Redis took 0.25 ms at most (median of 101).

### Quota modes

Batch mode has its default settings: batches of 50, reported every second.

| Setup | Requests/s, busy | p50, ms | p99, ms | Redis calls per request | The same, busy | Gateway CPU per request, busy, µs | Redis CPU per request, busy, µs |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| simple | 3313 (3076 to 3369) | 2.86 (2.82 to 2.92) | 9.57 (8.60 to 12.08) | 1.000 (1.000 to 1.000) | 1.000 (0.999 to 1.000) | 689 (678 to 729) | 96.1 (94.8 to 103.2) |
| batch | 3739 (3511 to 3826) | 2.32 (2.27 to 2.40) | 7.72 (7.45 to 16.66) | 0.111 (0.109 to 0.111) | 0.064 (0.063 to 0.065) | 618 (606 to 649) | 14.5 (14.0 to 16.1) |

### Quota modes, with a Redis that is further away

**Added delay:** a proxy between the gateways and Redis holds back every reply for 2 ms, as
if Redis were on another machine. A round trip then took 2.69 to 3.16 ms (lowest and highest median of 101).

| Setup | Requests/s, busy | p50, ms | p99, ms | Redis calls per request | The same, busy | Gateway CPU per request, busy, µs | Redis CPU per request, busy, µs |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| simple | 2837 (1295 to 2879) | 6.02 (5.88 to 8.93) | 14.37 (13.39 to 52.31) | 1.000 (1.000 to 1.002) | 1.000 (0.998 to 1.000) | 759 (752 to 1592) | 110.7 (109.9 to 202.1) |
| batch | 3728 (3622 to 3750) | 2.39 (2.25 to 2.50) | 12.74 (9.75 to 21.30) | 0.110 (0.108 to 0.111) | 0.064 (0.063 to 0.064) | 621 (612 to 624) | 15.8 (15.7 to 15.9) |

### Batch settings

How many requests a gateway borrows at once, and how often it reports what it used.

| Setup | Requests/s, busy | p50, ms | p99, ms | Redis calls per request | The same, busy | Gateway CPU per request, busy, µs | Redis CPU per request, busy, µs |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| batches of 10, every 1 s | 3551 (3300 to 3678) | 2.35 (2.32 to 2.40) | 7.92 (7.64 to 8.20) | 0.265 (0.263 to 0.265) | 0.223 (0.222 to 0.225) | 655 (627 to 686) | 43.6 (41.3 to 46.5) |
| batches of 50, every 1 s (default) | 3739 (3511 to 3826) | 2.32 (2.27 to 2.40) | 7.72 (7.45 to 16.66) | 0.111 (0.109 to 0.111) | 0.064 (0.063 to 0.065) | 618 (606 to 649) | 14.5 (14.0 to 16.1) |
| batches of 200, every 1 s | 3792 (3697 to 3875) | 2.27 (2.21 to 2.34) | 8.14 (7.49 to 16.33) | 0.082 (0.081 to 0.083) | 0.034 (0.033 to 0.035) | 609 (601 to 624) | 7.5 (7.2 to 7.5) |
| batches of 50, every 0.2 s | 3597 (3552 to 3754) | 2.35 (2.23 to 2.43) | 8.01 (7.83 to 22.08) | 0.382 (0.375 to 0.383) | 0.162 (0.157 to 0.163) | 642 (620 to 652) | 27.1 (25.0 to 27.3) |
| batches of 50, every 5 s | 3697 (2943 to 3835) | 2.27 (2.25 to 2.84) | 7.15 (6.55 to 38.94) | 0.056 (0.055 to 0.056) | 0.044 (0.044 to 0.046) | 622 (606 to 770) | 12.2 (11.6 to 17.5) |

### Batch settings, with a Redis that is further away

**Added delay:** 2 ms, as above.

| Setup | p50, ms | p99, ms | Redis calls per request |
| --- | ---: | ---: | ---: |
| batches of 10, every 1 s | 2.70 (2.49 to 3.62) | 15.01 (12.45 to 23.44) | 0.263 (0.262 to 0.264) |
| batches of 50, every 1 s (default) | 2.39 (2.25 to 2.50) | 12.74 (9.75 to 21.30) | 0.110 (0.108 to 0.111) |
| batches of 200, every 1 s | 2.27 (2.19 to 2.65) | 8.02 (7.46 to 11.47) | 0.074 (0.073 to 0.074) |
| batches of 50, every 0.2 s | 2.40 (2.27 to 2.55) | 10.87 (9.56 to 11.75) | 0.381 (0.376 to 0.385) |
| batches of 50, every 5 s | 2.24 (2.20 to 2.35) | 9.55 (9.18 to 10.23) | 0.058 (0.057 to 0.058) |

### Many quiet customers

The same traffic from more customers, so that each of them sends less. Every gateway holds a
lease for each active customer and reports it every second, whether or not it was used. With
1000 customers the warm-up is at least 15 s, because a customer's first request costs more.

| Setup | p50, ms | p99, ms | Redis calls per request |
| --- | ---: | ---: | ---: |
| simple, 30 customers | 2.86 (2.82 to 2.92) | 9.57 (8.60 to 12.08) | 1.000 (1.000 to 1.000) |
| batch, 30 customers | 2.32 (2.27 to 2.40) | 7.72 (7.45 to 16.66) | 0.111 (0.109 to 0.111) |
| simple, 1000 customers | 3.24 (3.19 to 3.54) | 15.45 (13.52 to 18.94) | 1.000 (0.999 to 1.000) |
| batch, 1000 customers | 3.14 (2.95 to 3.63) | 23.74 (21.72 to 44.54) | 2.218 (2.178 to 2.246) |

### Connections to backends

The gateway opens a new connection for every request, because Go would otherwise send some
requests a second time by itself. This is what that costs, in simple mode. The gateways reach
the backends by name, so each connection also needs a DNS lookup, which Docker answers. The last
row sends the load to the backends without a gateway, over connections that stay open: it shows
what the load generator and the machine can do.

| Setup | Requests/s, busy | p50, ms | p99, ms | Gateway CPU per request, busy, µs |
| --- | ---: | ---: | ---: | ---: |
| as it is | 3313 (3076 to 3369) | 2.86 (2.82 to 2.92) | 9.57 (8.60 to 12.08) | 689 (678 to 729) |
| backends by IP address, so no DNS lookup | 3632 (3443 to 3734) | 2.01 (1.93 to 2.04) | 4.77 (4.27 to 19.91) | 631 (612 to 648) |
| keep-alives on (unsafe, not an option) | 5826 (5038 to 5918) | 1.53 (1.51 to 1.53) | 2.97 (2.92 to 4.66) | 367 (362 to 411) |
| no gateway | 35771 (34081 to 37266) | 0.73 (0.72 to 0.74) | 1.60 (1.57 to 1.66) | - |

### Accuracy after crashes

The crash runs of `make chaos` with other batch settings, seeds 1 to 10 for each. The gateways
have all their other settings at the defaults and may use every CPU. *Over the limit* adds up what
customers got on top of their monthly limit, and shows the lowest and highest run.

| Setup | Requests served | Billing error | Over the limit, per run | Most, one customer | Failed checks |
| --- | ---: | ---: | ---: | ---: | ---: |
| simple mode | 56656 | 1016 (1.793%) | median 16.0 (0 to 103) | 41 | 0 |
| batches of 10, every 1 s | 57719 | 875 (1.516%) | median 31.0 (8 to 77) | 43 | 0 |
| batches of 50, every 1 s (default) | 59356 | 1080 (1.820%) | median 52.5 (13 to 100) | 55 | 0 |
| batches of 200, every 1 s | 62543 | 858 (1.372%) | median 57.0 (15 to 107) | 62 | 0 |
| batches of 50, every 0.2 s | 58924 | 1027 (1.743%) | median 29.0 (3 to 76) | 36 | 0 |
| batches of 50, every 5 s | 59114 | 845 (1.429%) | median 38.0 (5 to 98) | 47 | 0 |
<!-- end of benchmarks -->
