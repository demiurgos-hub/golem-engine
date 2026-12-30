# Movement replication fixture

Run from the module root on Linux. The Go overlay makes the two files in this directory visible only to the benchmark. It provides in-memory sessions that execute the production queue and packet encoder synchronously. An immediate successful acknowledgement retires each token. The production library has no benchmark entry points.

```sh
go test -overlay=golem/testdata/movementbench/overlay.json ./golem -run '^$' -bench MovementReplication -benchmem -cpu 1 -count 5
go test -overlay=golem/testdata/movementbench/overlay.json ./golem -run '^$' -bench MovementPartitionStream -benchmem -cpu 4 -count 3
go test ./golem-go-client -run '^$' -bench MovementPlayback -benchmem
```

## Initial measurements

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

Clock publication cost three allocations and 48 bytes per simulation tick in the direct fixture. The disabled direct fixture measured zero steady-state allocations. Enabling movement over clock-only added no allocations in either fixture at 200 entities and 60 Hz. Both wrapped cases used 1,212 allocations and 26,920 bytes per report period. The timed queue item adds eight bytes on amd64. Sample time is one uint64 per opted-in generated entity. There is no per-observer pose history on the server.

The separate 256-session, 100-entity partitioned stream fixture measured 111.28 µs with the clock off and 102.39 µs with it on, medians of three trials. Clock stamping makes this workload ineligible for parallel stream submission. This fixture isolates that switch and omits network writes.

### State datagrams per client

Packet sizes were checked after encoding. Rates multiply those counts by the modeled cadence. Both formats fit 36 records per 1,200-byte datagram in this fixture. A different record size can change the number of packets. The counts exclude reliable clock messages, full states and transport overhead.

| Moving entities | Packets per report | 20 Hz legacy → timed, B/s | 60 Hz legacy → timed, B/s |
| ---: | ---: | ---: | ---: |
| 50 | 2 | 33,200 → 33,360 | 99,600 → 100,080 |
| 100 | 3 | 65,800 → 66,040 | 197,400 → 198,120 |
| 200 | 6 | 131,600 → 132,080 | 394,800 → 396,240 |

### Client playback

One push and one sample 70 ms behind a 20 Hz linear input, five runs of one million iterations per runtime, yielded medians of 147.6 ns in Go, 97.7 ns in .NET 8 Release and 43.9 ns in Node 22.16.0. Go measured 1,752 bytes per interpolator and zero allocations per operation. The portable C# loop measured zero steady-state managed bytes. JavaScript reused preallocated inputs and outputs, but runtime heap allocations were not measured. These results exclude protocol decoding, callbacks and rendering. Mono, IL2CPP and browser frame-time costs require separate profiling.
