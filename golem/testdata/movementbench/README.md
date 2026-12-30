# Movement replication fixture

Run from the module root on Linux. The synthetic fixture overlays `bench.go` and `session.go` only for the benchmark. It provides in-memory sessions that execute the production queue and packet encoder synchronously. An immediate successful acknowledgement retires each token. The production library has no benchmark entry points.

```sh
go test -overlay=golem/testdata/movementbench/overlay.json ./golem -run '^$' -bench MovementReplication -benchmem -cpu 1 -count 5
go test -overlay=golem/testdata/movementbench/overlay.json ./golem -run '^$' -bench MovementPartitionStream -benchmem -cpu 4 -count 3
go test ./golem-go-client -run '^$' -bench MovementPlayback -benchmem
```

## Generated movement qualification

Run on Linux from the candidate module root with `GOWORK=off`. Point `BASE` to an unmodified archive of the reference engine. The generator builds each engine's own `golem-bake` and uses a Go overlay for the fixture. The modes below use the same four in-memory WebTransport peers and generated entity layout, with or without the optional sample tick.

```sh
export GOWORK=off
dir=golem/testdata/movementbench
out=$(mktemp -d)
python3 "$dir/generated.py" "$BASE" off "$out/base"
for mode in off off-sampled clock clock-sampled timed mixed; do
    python3 "$dir/generated.py" . "$mode" "$out/$mode"
done
focus='^BenchmarkGenerated$/^direct$/^60Hz$/^200$'
python3 "$dir/compare.py" "$out" --bench "$focus" --reports 15000 > "$out/focus.csv"
python3 "$dir/compare.py" "$out" > "$out/matrix.csv"
python3 "$dir/compare.py" "$out" --reports 1000 --ack-ticks 4 --sparse --oversized > "$out/sparse.csv"
python3 "$dir/compare.py" "$out" --bench "$focus" --rounds 14 --reports 30000 > "$out/extended.csv"
```

- **Base** runs the reference. **Off** and **clock** omit the schema declaration. **Off-sampled** and **clock-sampled** declare `movement_sample: [yaw]` with movement transmission disabled. Clock modes publish reliable server ticks.
- **Timed** enables movement on all four peers. **Mixed** enables it on two peers and reports every hundredth packet lost to the tracker across the four peers. Compare timed to clock-sampled to isolate enabling timing on an already opted-in type. Compare off-sampled to off for the cost of the schema declaration alone.
- All peers see every mover. Each period includes setters, interest, encoding, packing, queueing, packet assembly and feedback. At 20 Hz the cost includes two additional quiet simulation steps. IDs and revisions start at 65,536. XYZ and yaw change together in the dense run. Four other scalar fields put yaw at bit 7. A compact record including the prefix is 32 bytes.
- The second matrix delays tracker feedback by four 60 Hz simulation ticks (about 67 ms). The ring retires due tokens before replication, including on quiet steps. `--sparse` changes yaw every third report and a separate public scalar every fifth, staggered across movers. `--oversized` alternates 1,200 and 1,201 bytes on the last mover every twentieth report to force stream fallback. The three options can run independently. The driver reports index builds, packet loss and stream payload bytes including clock messages. It drains the transport synchronously, so the delay applies to replication tracking only.
- Each binary runs on logical CPU 2 by default. Change it with `--cpu`. The script rotates the first mode each round. The benchmark measures process user plus system CPU with Linux `getrusage` and elapsed time over the same loop. Setup, warmup, process startup, sockets, QUIC and rendering are excluded. Use `GOLEM_REPORT_LATENCY=1` on an individual binary for a separate 10,000-period percentile pass.

### Measured server cost

Ubuntu 26.04 under WSL2, Linux 6.18.33.2 x86-64, Intel Core Ultra 9 275HX, Go 1.26.12. Reference `04867d64`, candidate runtime and generator `64235eab`. Values are medians. A report covers all four observers. The first table uses 200 direct movers at 60 Hz, dense updates and immediate feedback.

| Mode | CPU µs, 7 × 15k | CPU µs, 14 × 30k | Elapsed µs, 14 × 30k | CPU range µs, 14 × 30k | B/report | Allocations/report |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| base | 26.35 | 28.49 | 28.54 | 26.04–46.41 | 0 | 0 |
| off | 27.76 | 27.43 | 27.45 | 26.42–44.56 | 0 | 0 |
| off-sampled | 27.49 | 28.28 | 28.31 | 25.93–41.28 | 0 | 0 |
| clock | 29.00 | 29.07 | 29.07 | 26.57–43.54 | 40 | 2 |
| clock-sampled | 27.32 | 29.86 | 29.86 | 26.19–47.82 | 40 | 2 |
| timed | 28.10 | 29.63 | 29.64 | 26.38–39.52 | 40 | 2 |
| mixed | 36.72 | 38.87 | 38.91 | 35.71–66.10 | 42 | 2 |

In the longer dense runs, timed CPU relative to base was +4.00%, off was -3.73% and off-sampled was -0.75%. Timed relative to clock-sampled was -0.78%. These are ratios of medians. The shorter focused timed comparison gave +6.66%. Measuring CPU and elapsed over the same loop largely resolves the discrepancy between those metrics within a trial. Run-to-run variation remains large. **Neither sub-1% CPU overhead nor disabled-path equivalence is established.** Repeat on isolated native Linux before making a capacity claim.

### CPU across workloads

The following matrices report median process CPU in µs per report for seven rounds. Short trials are particularly sensitive to scheduling and processor speed changes under WSL2. Use the longer runs above for the focused comparison. Mixed includes 1% synthetic loss and a different peer mix.

#### Dense, immediate feedback, 2,000 reports per trial

| Encoder | Hz | Movers | Base | Off | Off-sampled | Clock | Clock-sampled | Timed | Mixed |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| direct | 20 | 50 | 12.16 | 20.50 | 12.72 | 11.59 | 12.54 | 13.70 | 14.74 |
| direct | 20 | 100 | 21.02 | 34.61 | 26.84 | 22.21 | 21.25 | 26.97 | 24.36 |
| direct | 20 | 200 | 40.71 | 64.59 | 51.68 | 41.29 | 42.98 | 59.90 | 43.55 |
| direct | 60 | 50 | 7.17 | 9.27 | 7.90 | 7.89 | 7.75 | 9.36 | 8.65 |
| direct | 60 | 100 | 19.73 | 15.08 | 14.02 | 15.21 | 13.85 | 19.13 | 16.57 |
| direct | 60 | 200 | 29.78 | 42.83 | 26.86 | 27.75 | 27.41 | 38.03 | 45.36 |
| wrapped | 20 | 50 | 34.39 | 47.08 | 39.09 | 35.50 | 31.68 | 41.35 | 40.81 |
| wrapped | 20 | 100 | 70.98 | 73.68 | 65.75 | 64.76 | 63.50 | 69.13 | 80.53 |
| wrapped | 20 | 200 | 144.54 | 160.69 | 157.95 | 134.77 | 119.49 | 162.05 | 147.91 |
| wrapped | 60 | 50 | 31.51 | 43.38 | 28.36 | 28.28 | 28.61 | 36.38 | 28.67 |
| wrapped | 60 | 100 | 55.03 | 82.27 | 53.36 | 54.15 | 56.53 | 70.01 | 68.43 |
| wrapped | 60 | 200 | 107.44 | 151.06 | 130.33 | 132.68 | 119.88 | 148.94 | 153.33 |

#### Sparse with delayed ACKs and stream fallback, 1,000 reports per trial

| Encoder | Hz | Movers | Base | Off | Off-sampled | Clock | Clock-sampled | Timed | Mixed |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| direct | 20 | 50 | 20.22 | 19.49 | 21.73 | 24.47 | 21.88 | 21.50 | 21.84 |
| direct | 20 | 100 | 35.10 | 36.09 | 36.58 | 35.02 | 43.24 | 36.86 | 39.22 |
| direct | 20 | 200 | 66.20 | 68.84 | 68.10 | 69.07 | 90.35 | 91.91 | 77.52 |
| direct | 60 | 50 | 20.22 | 19.56 | 19.59 | 22.84 | 29.29 | 22.41 | 22.79 |
| direct | 60 | 100 | 43.20 | 39.68 | 36.20 | 37.98 | 46.31 | 49.55 | 43.33 |
| direct | 60 | 200 | 77.08 | 74.01 | 79.83 | 87.22 | 89.77 | 77.81 | 89.31 |
| wrapped | 20 | 50 | 36.63 | 33.37 | 36.66 | 38.07 | 36.78 | 36.08 | 36.10 |
| wrapped | 20 | 100 | 70.85 | 67.88 | 65.70 | 65.58 | 67.51 | 71.40 | 72.09 |
| wrapped | 20 | 200 | 131.63 | 135.86 | 132.83 | 153.60 | 139.77 | 162.15 | 140.07 |
| wrapped | 60 | 50 | 36.71 | 30.01 | 46.40 | 31.99 | 31.41 | 30.41 | 31.89 |
| wrapped | 60 | 100 | 59.71 | 58.90 | 60.31 | 79.72 | 80.02 | 68.64 | 62.27 |
| wrapped | 60 | 200 | 117.89 | 122.13 | 125.98 | 134.81 | 156.70 | 123.69 | 141.03 |

### Wire cost and storage

Measured state datagram bytes per second per client, including the Golem packet header. Each cell compares base to timed. Off, off-sampled, clock and clock-sampled all matched base datagrams. The reliable stream and transport overhead are separate. Changing record size can change the packet count.

| Movers | Hz | Dense B/s | Sparse B/s |
| ---: | ---: | ---: | ---: |
| 50 | 20 | 33,200 → 33,360 | 32,560 → 32,720 |
| 50 | 60 | 99,600 → 100,080 | 109,440 → 109,920 |
| 100 | 20 | 65,800 → 66,040 | 65,160 → 65,400 |
| 100 | 60 | 197,400 → 198,120 | 221,040 → 222,000 |
| 200 | 20 | 131,600 → 132,080 | 130,960 → 131,440 |
| 200 | 60 | 394,800 → 396,240 | 442,440 → 444,120 |

- At 200 movers and 60 Hz the dense case packs 36 records per full datagram. Six packets per report add 1,440 B/s per client (+0.36%). The timed stream also averaged about 7 B/s per client for heartbeats.
- The delayed sparse case built the outstanding-mask index four times per report at 60 Hz and twelve times at 20 Hz across four peers. With 200 movers at 60 Hz, overlapping fields raised the packet count to seven per report. Timed added 1,680 datagram B/s. The logical stream averaged 5,456 B/s on base, 5,873 on clock-sampled and 6,311 on timed per client. The oversized record and recovery contribute to those stream totals.
- The generated mover grew from 120 to 128 bytes on amd64 when sampling was declared, even with timing off. The server stores no per-observer pose history. The delayed-feedback ring exists only in the benchmark.
- At 200 movers and 60 Hz, direct dense clock-sampled and timed each allocated 40 bytes in two allocations per report. Direct sparse clock-sampled and timed measured 365 and 386 bytes respectively in four allocations each. Dense wrapped clock-sampled and timed each made 411 allocations, using 17,312 and 20,512 bytes respectively. The additional temporary storage was 16 bytes per mover.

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
