# Movement replication fixture

Run from the module root on Linux. The synthetic fixture overlays `bench.go` and `session.go` only for the benchmark. It provides in-memory sessions that execute the production queue and packet encoder synchronously. An immediate successful acknowledgement retires each token. The production library has no benchmark entry points.

```sh
go test -overlay=golem/testdata/movementbench/overlay.json ./golem -run '^$' -bench MovementReplication -benchmem -cpu 1 -count 5
go test -overlay=golem/testdata/movementbench/overlay.json ./golem -run '^$' -bench MovementPartitionStream -benchmem -cpu 4 -count 3
go test ./golem-go-client -run '^$' -bench MovementPlayback -benchmem
```

## Generated movement qualification

The generated fixture builds the engine's own `golem-bake`, generates a 3D mover, then compiles the consumer against that exact source tree. No engine checkout is edited. Use a clean archive of `develop` at the comparison revision for `$BASE`. Run these commands from the candidate module root on Linux with `GOWORK=off`.

```sh
tool=golem/testdata/movementbench/generated.py
out=$(mktemp -d)
python3 "$tool" "$BASE" off "$out/base"
for mode in off clock timed mixed; do
    python3 "$tool" . "$mode" "$out/$mode"
done
for mode in base off clock timed mixed; do
    GOLEM_REPORT_LATENCY=1 taskset -c 2 "$out/$mode" -test.run '^$' \
        -test.bench BenchmarkGenerated -test.benchtime=10000x -test.benchmem -test.cpu=1
done
```

All four observers see every entity. On a reporting step, the generated setters change XYZ and yaw. The four dormant scalars put yaw in bit 7. IDs and revisions start at 65,536, so the four-byte prefix and compact record total 32 bytes. Each report includes the cost of the interim quiet ticks at 20 Hz. Direct and embedded wrapper variants run separately. Off and clock-only schemas omit the movement declaration. Timed enables all four peers. Mixed enables two peers and reports every hundredth packet lost to the real tracker, with immediate positive feedback for the others. The measured packet counts include retries. The overlay supplies in-memory sessions and drains them synchronously. Separate tests exercise real WebTransport.

### CPU and allocations

Ubuntu 26.04, Linux 6.18.33.2 under WSL2, Intel Core Ultra 9 275HX, Go 1.26.12. The reference was `04867d64`. Each binary ran on logical CPU 2. At 200 direct movers reporting at 60 Hz we rotated the four modes through 12 rounds of 30,000 report periods each. Process CPU is the sum of child user and system time divided by the report count, including process startup and warmup. The benchmark includes setters, interest, encoding, packing, queueing, packet assembly and feedback. It excludes sockets, QUIC, real scheduling delays and rendering.

| Mode | CPU µs/report, median | Range | Bytes allocated/report | Allocations/report |
| --- | ---: | ---: | ---: | ---: |
| Develop | 29.56 | 26.93–34.46 | 0 | 0 |
| Disabled | 30.04 | 27.62–32.98 | 0 | 0 |
| Clock only | 31.14 | 27.86–35.38 | 40 | 2 |
| Timed | 30.02 | 27.34–34.78 | 40 | 2 |

The timed median was 1.56% above develop and the disabled median was 1.63% above develop. Both differences fall within the run-to-run spread. **These results establish neither the sub-1% CPU target nor disabled-path equivalence.** Repeat the interleaved runs on an isolated native Linux host before making either claim.

The calibrated matrix below reports median **elapsed** microseconds per report from five rounds at 250 ms per case, rotating process order. These runs used the multi-packet steady-state path at `6b0f356`. The later guard against rescanning previously queued records affects only a switch from ordinary to exceptional records within one pass.

| Encoder | Hz | Entities | Develop | Disabled | Clock only | Timed | Mixed with loss |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Direct | 20 | 50 | 12.98 | 12.99 | 13.05 | 14.37 | 14.15 |
| Direct | 20 | 100 | 26.60 | 23.27 | 26.72 | 25.54 | 25.56 |
| Direct | 20 | 200 | 52.77 | 45.26 | 44.48 | 48.13 | 46.45 |
| Direct | 60 | 50 | 8.73 | 9.06 | 8.45 | 10.96 | 8.63 |
| Direct | 60 | 100 | 15.64 | 14.68 | 17.12 | 18.21 | 18.44 |
| Direct | 60 | 200 | 29.32 | 33.05 | 32.32 | 36.10 | 37.95 |
| Wrapped | 20 | 50 | 40.13 | 37.18 | 35.73 | 43.70 | 38.48 |
| Wrapped | 20 | 100 | 80.07 | 68.77 | 72.89 | 78.92 | 71.82 |
| Wrapped | 20 | 200 | 156.63 | 140.32 | 123.45 | 146.87 | 133.96 |
| Wrapped | 60 | 50 | 33.70 | 31.30 | 30.43 | 35.42 | 30.25 |
| Wrapped | 60 | 100 | 68.79 | 64.24 | 63.04 | 67.61 | 61.18 |
| Wrapped | 60 | 200 | 132.42 | 117.18 | 135.97 | 122.19 | 140.51 |

For the final packing code, a separate per-report pass timed 10,000 periods at 200 direct movers and 60 Hz. Each mode ran once with `GOLEM_REPORT_LATENCY=1`. The table shows elapsed time in microseconds, including scheduling interruptions. High percentiles varied substantially in WSL2.

| Mode | p50 | p95 | p99 |
| --- | ---: | ---: | ---: |
| Develop | 24.47 | 60.19 | 67.66 |
| Disabled | 24.51 | 60.82 | 74.41 |
| Clock only | 24.73 | 64.49 | 104.91 |
| Timed | 24.74 | 62.78 | 77.69 |
| Mixed with loss | 27.23 | 75.95 | 157.21 |

For lossless direct delivery the measured datagram rates match the table below. At 200 entities and 60 Hz the increase is 1,440 B/s per client (+0.36%). The four-byte trailer is the only added datagram data for this layout. A packet close to the limit can require an extra datagram or a reliable fallback. The mixed mode at 20 Hz can also send repairs between reporting ticks.

Clock publication now costs two allocations per simulation step. At 200 movers and 60 Hz the wrapped path measured 411 allocations per report in both clock-only and timed modes. Timed used 20,512 bytes versus 17,312 bytes for clock-only, an additional 16 bytes per mover for the larger temporary encoding. The direct path avoids that cost. On amd64 removing the unused queue timestamp saves 24 bytes, leaving the timed queue entry 16 bytes smaller than develop. Workers store one epoch and one atomic step tick each. There is no movement history per observer on the server.

Parallel stream submission now honors the clock. In the 256-session, 100-entity fixture with four logical CPUs, medians across five 500 ms trials were 132.14 µs with the clock off and 144.70 µs with the clock on. This is a separate stream workload.

### Client measurements after correction

- Go measured 90.29 ns per push and sample, median of five trials. A history occupies 1,752 bytes. The allocation tests cover raw pushes and callback application.
- Standalone Mono 6.14 and .NET 8 Release measured 256.58 and 118.11 ns per `Apply` and sample respectively, medians of five one-million-iteration passes after warmup. Both recorded zero steady-state managed allocations in these loops.
- Headless Chromium 147 applied and sampled 200 entities in 0.015 ms median, 0.040 ms p95 and 0.045 ms p99. Each observation averaged 20 iterations, with 500 observations after warmup. Browser heap growth cannot establish zero allocations.

These client measurements exclude transport, decoding, callbacks and rendering. The generated Unity compact decoder reuses the bounded header reader. Reader and delta objects can still allocate. Unity Editor, IL2CPP, device performance and browser transport-worker timing require separate validation.

## Initial synthetic measurements

The following data predates the queue, packing, playback and clock changes above.

Ubuntu 26.04 under WSL2, Linux 6.18.33.2 x86-64, Core Ultra 9 275HX, Go 1.26.12. The replication fixture was pinned to logical CPU 2. Numbers below are medians of five short runs. The reference used an archive of develop at `04867d64` with the fixture's new config, negotiation, timing reads and timed case omitted. The reference and initial implementation were interleaved at 100 ms per case. The optimized candidate ran separately at 140 ms per case. Setup and warmup were excluded.

Each operation models one synchronized movement report period at a 60 Hz simulation rate, including two quiet steps for 20 Hz. Four observers see every entity. The fixture writes 32-byte compact records with a synthetic four-float body, three-byte ID and revision, two-byte mask and four-byte prefix. The wrapper deliberately takes the non-direct serialization path. It models neither application logic nor specific generated game setters. Timing includes interest, dirty processing, packing, queueing, packet assembly and token retirement. It excludes sockets, QUIC, realistic loss, rendering and scheduling delays.

### Microseconds per report period

| Encoder | Hz | Entities | Develop off | Candidate off | Clock only | Timed |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Direct | 20 | 50 | 11.09 | 8.85 | 9.21 | 9.14 |
| Direct | 20 | 100 | 19.61 | 18.18 | 16.81 | 17.23 |
| Direct | 20 | 200 | 33.68 | 31.51 | 30.19 | 34.12 |
| Direct | 60 | 50 | 5.89 | 6.13 | 6.00 | 5.72 |
| Direct | 60 | 100 | 14.77 | 10.77 | 11.39 | 11.62 |
| Direct | 60 | 200 | 24.61 | 20.72 | 21.09 | 20.16 |
| Wrapped | 20 | 50 | 38.25 | 32.16 | 33.50 | 35.70 |
| Wrapped | 20 | 100 | 66.52 | 61.74 | 63.54 | 70.31 |
| Wrapped | 20 | 200 | 172.42 | 121.72 | 117.97 | 131.62 |
| Wrapped | 60 | 50 | 35.27 | 27.05 | 29.56 | 29.38 |
| Wrapped | 60 | 100 | 74.62 | 53.21 | 53.92 | 57.37 |
| Wrapped | 60 | 200 | 130.76 | 126.16 | 119.88 | 130.49 |

The sub-1% target and disabled-path equivalence remain unverified. These are elapsed times. At 200 entities and 60 Hz, individual timed runs ranged from 19.03 to 24.00 µs direct and 112.62 to 173.90 µs wrapped. The direct path captures the sample during the original flush. A wrapper needs a revision check and another lock to respect custom encoders. Repeat on isolated native Linux with generated game entities before drawing capacity conclusions.

Clock publication cost three allocations and 48 bytes per simulation tick in the direct fixture. The disabled direct fixture measured zero steady-state allocations. Enabling movement over clock-only added no allocations in either fixture at 200 entities and 60 Hz. Both wrapped cases used 1,212 allocations and 26,920 bytes per report period. The initial timed queue item added eight bytes on amd64. Sample time is one uint64 per opted-in generated entity. There is no per-observer pose history on the server.

The separate 256-session, 100-entity partitioned stream fixture measured 111.28 µs with the clock off and 102.39 µs with it on, medians of three trials. In that version clock stamping disabled parallel stream submission. This fixture isolates that switch and omits network writes.

### State datagrams per client

Packet sizes were checked after encoding. Rates multiply those counts by the modeled cadence. Both formats fit 36 records per 1,200-byte datagram in this fixture. A different record size can change the number of packets. The counts exclude reliable clock messages, full states and transport overhead.

| Moving entities | Packets per report | 20 Hz legacy → timed, B/s | 60 Hz legacy → timed, B/s |
| ---: | ---: | ---: | ---: |
| 50 | 2 | 33,200 → 33,360 | 99,600 → 100,080 |
| 100 | 3 | 65,800 → 66,040 | 197,400 → 198,120 |
| 200 | 6 | 131,600 → 132,080 | 394,800 → 396,240 |

### Client playback

One push and one sample 70 ms behind a 20 Hz linear input, five runs of one million iterations per runtime, yielded medians of 147.6 ns in Go, 97.7 ns in .NET 8 Release and 43.9 ns in Node 22.16.0. Go measured 1,752 bytes per interpolator and zero allocations per operation. The portable C# loop measured zero steady-state managed bytes. JavaScript reused preallocated inputs and outputs, but runtime heap allocations were not measured. These results exclude protocol decoding, callbacks and rendering. Mono, IL2CPP and browser frame-time costs require separate profiling.
