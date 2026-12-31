# Movement replication fixture

Run from the module root on Linux. The synthetic fixture overlays `bench.go` and `session.go` only for the benchmark. It provides in-memory sessions that execute the production queue and packet encoder synchronously. An immediate successful acknowledgement retires each token. The production library has no benchmark entry points.

```sh
go test -overlay=golem/testdata/movementbench/overlay.json ./golem -run '^$' -bench MovementReplication -benchmem -cpu 1 -count 5
go test -overlay=golem/testdata/movementbench/overlay.json ./golem -run '^$' -bench MovementPartitionStream -benchmem -cpu 4 -count 3
go test ./golem-go-client -run '^$' -bench MovementPlayback -benchmem
```

## Generated movement qualification

Use Linux with Go, Python 3.10+ and `taskset`. Run from the candidate module root. Set `BASE` to an unmodified archive of the reference engine. Each build uses that engine's own `golem-bake` and overlays the same in-memory peers and feedback driver. The overlay never changes either engine on disk.

```sh
export GOWORK=off
dir=golem/testdata/movementbench
out=$(mktemp -d)
for mode in base off off-sampled clock clock-sampled timed mixed; do
    root=. m=$mode
    if [ "$mode" = base ]; then root=$BASE m=off; fi
    python3 "$dir/generated.py" "$root" "$m" "$out/$mode"
    python3 "$dir/generated.py" "$root" "$m" "$out/$mode-padding" --oversized-field
done
run_matrix() {
    name=$1
    shift
    python3 "$dir/compare.py" "$out" --summary "$out/$name-summary.csv" "$@" > "$out/$name.csv"
}
focus='^BenchmarkGenerated$/^direct$/^(20|60)Hz$/^200$'
run_matrix matrix --reports 1200
run_matrix recovery --reports 600 --ack-ticks 4 --sparse --oversized
run_matrix clean --reports 2400 --bench "$focus" --ack-ticks 4
run_matrix loss --reports 2400 --bench "$focus" --ack-ticks 4 --loss-percent 1
run_matrix focus --bench '^BenchmarkGenerated$/^direct$/^60Hz$/^200$' --reports 15000
run_matrix bytes --bench "$focus" --ack-ticks 4 --sparse --oversized-field --reports 1200
```

### What each comparison measures

- **Base** runs the reference. **Off** and **clock** omit the schema declaration. **Off-sampled** and **clock-sampled** declare `movement_sample: [yaw]` with movement transmission disabled. Clock modes publish reliable server ticks. Compare off to base for the disabled path and off-sampled to off for the schema cost.
- **Timed** enables timing on all four peers. **Mixed** enables it on two. Compare timed to clock-sampled to isolate transmission on an opted-in type. Both mixed and timed run loss-free by default.
- All four peers see every mover. Each report includes setters, interest, encoding, packing, queueing, packet assembly and feedback. At 20 Hz the cost includes two additional quiet simulation ticks. IDs and revisions start at 65,536. Four extra floats put yaw at bit 7. A dense XYZ and yaw record is 32 bytes including its prefix.
- The default schema uses the fixed-scalar compact encoder. The build checks the emitted code. `--oversized-field` selects a separate binary with a bytes field and the general encoder. `--oversized` selects that same binary and alternates 1,200 and 1,201 bytes on the last mover every twentieth report. Use these two runs to isolate fallback from the change of encoder.
- With `--sparse`, yaw changes every third report and another scalar every fifth, staggered across movers. The last mover continues sending XYZ and yaw every report so its next compact covers all movement fields streamed while awaiting a receipt.
- `--ack-ticks` delays both datagram feedback and receipts for actual reliable refresh markers by the selected number of 60 Hz simulation ticks. The driver applies due feedback before replication, including on quiet ticks. Zero gives immediate feedback. Each bytes build tests two consecutive recovery cycles on both paths at zero and four ticks. The driver counts receipts and logical stream bytes, including heartbeats.
- `--loss-percent` independently sets the probability of reporting a lost datagram in every mode. A reproducible random sequence per peer avoids always dropping the same peer's packets. Equal packet sequences get identical losses. The reported rate is the observed fraction of packets marked lost. Stream receipts remain reliable. The transport drains synchronously, so only replication feedback is delayed or lost.
- The default is seven rounds on logical CPU 2. Change these with `--rounds` and `--cpu`. Each round shuffles mode order reproducibly (`--seed`). The CSV records the order, workload, process user plus system CPU from Linux `getrusage` and elapsed time over the same loop. `--summary` gives the median of same-round ratios and the count of rounds in which the mode cost more. Setup, warmup, process startup, sockets, QUIC and rendering are excluded. Use `GOLEM_REPORT_LATENCY=1` on an individual binary for a separate 10,000-period percentile pass.

### Measured server cost

Ubuntu 26.04 under WSL2, Linux 6.18.33.2 x86-64, Intel Core Ultra 9 275HX, Go 1.26.12, logical CPU 2. Reference `04867d64`, candidate runtime and generator `3ca8ae8`. These results replace earlier generated measurements that always included a bytes field, combined mixed clients with loss and omitted refresh receipts.

For 200 direct movers at 60 Hz with dense scalar changes and immediate ACKs, seven rounds of 15,000 reports gave the following medians. A report covers all four observers.

| Mode | CPU µs | Elapsed µs | CPU range µs | B/report | Allocations/report |
| --- | ---: | ---: | ---: | ---: | ---: |
| base | 27.82 | 27.82 | 26.10–39.60 | 0 | 0 |
| off | 26.67 | 26.67 | 25.05–38.56 | 0 | 0 |
| off-sampled | 26.57 | 26.57 | 25.43–37.59 | 0 | 0 |
| clock | 29.96 | 29.96 | 25.85–42.60 | 40 | 2 |
| clock-sampled | 27.97 | 27.97 | 26.53–34.64 | 40 | 2 |
| timed | 27.41 | 27.41 | 25.99–33.64 | 40 | 2 |
| mixed | 27.11 | 27.11 | 26.15–32.10 | 40 | 2 |

The median paired CPU change for timed compared with base was +1.17% (higher in 4 of 7 rounds). Compared with clock-sampled it was −2.72% (higher in 3 of 7). Off compared with base was −4.03% (higher in 2 of 7). The spread is too large to establish sub-1% overhead or disabled-path equivalence. Repeat on isolated native Linux before making capacity claims.

### Quiet ticks and independent loss controls

With 200 direct movers and four ticks of feedback delay, 20 Hz updates required **4 index builds per report instead of 12** across four peers. The two quiet simulation steps required none. At 60 Hz both builds needed four. The counts held in the clean and loss runs. A reduction in index builds does not imply the same reduction in total CPU.

Median CPU µs per report, seven rounds of 2,400 reports each. The 1% setting produced 1.01% observed loss in all modes. Each new dense report already covers the previous fields, so these runs had the same packet counts with and without loss.

| Hz | Loss | Base | Off | Off-sampled | Clock | Clock-sampled | Timed | Mixed |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 20 | 0% | 42.90 | 43.95 | 43.36 | 40.19 | 41.46 | 40.70 | 43.70 |
| 60 | 0% | 28.60 | 39.53 | 31.15 | 30.28 | 33.21 | 30.71 | 29.38 |
| 20 | 1.01% | 45.19 | 39.72 | 42.74 | 42.75 | 50.67 | 42.26 | 43.49 |
| 60 | 1.01% | 34.15 | 30.60 | 32.95 | 30.26 | 31.42 | 32.09 | 34.74 |

### CPU across workloads

Median process CPU in µs per report for all four peers. The scalar workload uses dense changes and immediate ACKs (1,200 reports per round). Recovery uses sparse changes, four ticks of ACK delay and an oversized field every twentieth report (600 reports per round). Each row represents seven rounds. Both workloads use zero loss.

| Path | Hz | Movers | Scalar base | Off | Clock-sampled | Timed | Mixed | Recovery base | Off | Clock-sampled | Timed | Mixed |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| direct | 20 | 50 | 13.00 | 21.43 | 13.43 | 12.60 | 14.72 | 18.29 | 17.17 | 17.07 | 17.37 | 19.44 |
| direct | 20 | 100 | 22.44 | 21.84 | 20.49 | 20.83 | 22.98 | 35.08 | 37.65 | 39.76 | 34.00 | 37.22 |
| direct | 20 | 200 | 46.49 | 53.25 | 39.77 | 43.76 | 41.79 | 71.05 | 60.52 | 68.48 | 78.83 | 66.98 |
| direct | 60 | 50 | 13.03 | 10.18 | 9.24 | 7.14 | 8.05 | 17.14 | 17.12 | 19.33 | 19.80 | 19.18 |
| direct | 60 | 100 | 21.93 | 13.54 | 15.78 | 13.82 | 13.63 | 34.89 | 42.88 | 44.25 | 36.80 | 41.00 |
| direct | 60 | 200 | 28.41 | 28.07 | 42.26 | 27.38 | 27.71 | 78.34 | 82.68 | 71.64 | 92.83 | 89.58 |
| wrapped | 20 | 50 | 32.55 | 42.11 | 34.83 | 33.94 | 34.46 | 33.44 | 31.67 | 35.83 | 36.11 | 36.85 |
| wrapped | 20 | 100 | 68.77 | 98.23 | 67.19 | 74.88 | 65.31 | 73.05 | 78.38 | 66.87 | 69.82 | 64.28 |
| wrapped | 20 | 200 | 123.91 | 167.43 | 141.93 | 144.44 | 156.38 | 136.79 | 174.11 | 124.05 | 141.51 | 150.85 |
| wrapped | 60 | 50 | 31.39 | 36.73 | 27.75 | 34.09 | 42.88 | 30.32 | 32.78 | 28.41 | 32.84 | 40.46 |
| wrapped | 60 | 100 | 51.84 | 61.42 | 58.09 | 67.87 | 77.09 | 66.55 | 65.13 | 58.15 | 79.41 | 65.81 |
| wrapped | 60 | 200 | 110.90 | 119.26 | 109.92 | 123.51 | 131.87 | 117.22 | 113.76 | 130.29 | 156.08 | 140.70 |

The timed build used more CPU than base in 54 of 84 paired trials in each matrix. Against clock-sampled the counts were 45 of 84 for scalar and 54 of 84 for recovery. Short runs varied considerably even within a mode. Compare paired changes using the summary CSV rather than dividing table medians.

### Wire cost and storage

Measured B/s per client from base to timed. Datagram totals include the Golem packet header. The reliable column counts logical outbound stream bytes, including refresh markers and clock messages. These totals exclude client ACK bytes and transport overhead.

| Movers | Hz | Scalar datagrams | Recovery datagrams | Recovery stream |
| ---: | ---: | ---: | ---: | ---: |
| 50 | 20 | 33,200 → 33,360 | 33,136 → 33,296 | 1,276 → 1,312 |
| 50 | 60 | 99,600 → 100,080 | 110,976 → 111,456 | 4,024 → 4,202 |
| 100 | 20 | 65,800 → 66,040 | 65,736 → 65,976 | 1,276 → 1,312 |
| 100 | 60 | 197,400 → 198,120 | 222,576 → 223,536 | 4,024 → 4,202 |
| 200 | 20 | 131,600 → 132,080 | 131,536 → 132,016 | 1,276 → 1,312 |
| 200 | 60 | 394,800 → 396,240 | 443,976 → 445,656 | 4,024 → 4,202 |

- At 200 movers and 60 Hz the scalar case fits 36 records per full datagram. Six packets per report add 1,440 B/s per client (+0.36%). The timed stream adds about 7 B/s per client for heartbeats.
- In the recovery workload each peer acknowledged exactly one marker per 20 reports. At 200 movers and 60 Hz, overlapping fields raised the count to seven packets per report. Timing added 1,680 datagram B/s and 178 stream B/s over base. With the same bytes schema and no oversized writes, timed traffic at that cadence was 446,040 datagram B/s, about 7 stream B/s and zero refresh receipts.
- Declaring movement sampling increased the generated mover from 96 to 104 bytes for the scalar schema, and from 120 to 128 bytes with the bytes field on amd64. The server stores no per-observer pose history. Delayed feedback storage exists only in this fixture.
- At 200 movers and 60 Hz, direct scalar clock-sampled and timed each allocated 40 bytes in two allocations per report. The corresponding recovery cases averaged 308 and 310 bytes per report. Wrapped scalar clock-sampled and timed each made 411 allocations per report, using 17,312 and 20,512 bytes respectively.

An earlier parallel stream control on this branch used 256 sessions, 100 entities and four logical CPUs. Across five 500 ms trials it measured 132.14 µs with the clock off and 144.70 µs with it on. That separate stream workload predates this recheck.

### Playback cost

- Go measured 80.89 ns per push and sample, median of five trials. A history occupies 1,752 bytes. The allocation tests cover raw pushes and callback application.
- Standalone Mono 6.14 and .NET 8 Release measured 271.99 and 63.79 ns per `Apply` and sample respectively, medians of five one-million-iteration passes after warmup. Both recorded zero steady-state managed allocations in these loops.
- Headless Chromium 147 applied and sampled 200 entities in 0.015 ms median, 0.040 ms p95 and 0.045 ms p99. Each observation averaged 20 iterations, with 500 observations after warmup. Browser heap growth cannot establish zero allocations.

These client measurements exclude transport, decoding, callbacks and rendering. Reader and delta objects can still allocate. Unity Editor, IL2CPP, device performance and browser transport-worker timing require separate validation.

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

## Independent publication frequency

Use `paced` for the rate-enabled bindings and `timed` for the unchanged schema. Both modes in `BenchmarkMovementRate` write XYZ and yaw on **every** tick at a simulated 60 Hz. Each iteration advances one tick. The older `BenchmarkGenerated` cases advance a reporting period and skip the intervening writes.

```sh
out=$(mktemp -d)
for mode in timed paced; do
    python3 golem/testdata/movementbench/generated.py . "$mode" "$out/$mode.test"
    taskset -c 2 "$out/$mode.test" -test.run='^$' -test.bench='^BenchmarkMovementRate$' \
        -test.benchmem -test.cpu=1 -test.benchtime=120x -test.count=3
done
```

The build also runs the generated fixture tests. Use `GOFLAGS=-race` for a separate correctness build. The tests exercise 3D direct and wrapped entities with four-tick feedback delay, a non-divisor rate and allocation checks on the generated scheduler and compact encoder.

### Linux qualification

Ubuntu 26.04 on WSL2, kernel 6.18.33.2, Intel Core Ultra 9 275HX, Go 1.26.12 linux/amd64, one CPU pinned. The timing trials used runtime ed2544d8. A confirming run after the sparse field correction matched the cadence, packet sizes, counts and allocation counts in all 20 cases. Medians of three trials of 120 ticks after 64 warmup ticks. Each of 64 in-memory WebTransport peers saw all 2,048 movers. The driver drained production queues and encoded packets with immediate ACKs. CPU and elapsed time include setters, interest, serialization, fan-out and packet assembly. Traffic excludes clock heartbeats, QUIC/IP headers and network I/O. There is no game simulation or renderer in the fixture.

| Hz | Records/tick | B/s/client | Packets/s/client | Direct CPU ms/tick | Direct p95 ms | Wrapped CPU ms/tick | Wrapped p95 ms |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 10 | 341–342 | 675,760 | 600 | 0.54 | 1.15 | 2.23 | 3.66 |
| 15 | 512 | 1,013,640 | 900 | 0.76 | 1.62 | 3.13 | 4.69 |
| 20 | 682–683 | 1,349,480 | 1,140 | 0.87 | 1.95 | 4.54 | 7.16 |
| 30 | 1,024 | 2,025,240 | 1,740 | 1.17 | 1.97 | 6.49 | 8.68 |
| 60 | 2,048 | 4,048,440 | 3,420 | 2.43 | 4.75 | 23.82 | 35.93 |

The generated mover grew from 104 to 136 bytes when opted in. Direct delivery held at 40 B and two allocations per tick across all five rates, matching the unpaced baseline. The scheduler and compact encoder alone measured zero allocations. Wrapped delivery at 20 Hz used 72,181 B and 1,378 allocations per tick. The 60 Hz wrapped workload exceeded the 16.67 ms tick budget and used about 25 MB per tick even on the reference build. Its per-recipient fallback records fill a 4 MiB slab before capacity growth, beyond the pool's retention limit. This allocation threshold makes the large wrapped speedup workload-specific.

The smaller 200-mover, four-peer case used 132,080 B/s/client at 20 Hz and 396,240 at 60 Hz. Direct CPU was 16 and 24 µs/tick respectively, wrapped CPU 44 and 125 µs/tick. WSL2 scheduling and host load affected timings across runs. Use the record counts and encoded sizes as deterministic checks.

### Default-path control

With no rate declared, compare the same `timed` benchmark against an archive of `develop` at `9fd18e15`. Packet sizes, counts and allocations matched. Four alternating 240-tick runs at 2,048 movers and 64 peers gave median CPU times of 2.12 ms on the reference and 2.17 ms on the candidate for direct delivery. Wrapped delivery measured 21.09 and 21.00 ms respectively.

With 200 movers and four peers the short trials were noisy. Across 24 alternating pairs of 6,000 direct ticks, median CPU was 31.2 µs on the reference and 32.8 µs on the candidate. Individual runs ranged from 24 to 51 µs. A small default-path CPU cost remains possible. Six alternating pairs of 10,020 wrapped ticks measured 147 and 138 µs respectively.
