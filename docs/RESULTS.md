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
