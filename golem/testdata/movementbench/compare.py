"""Shuffle prebuilt Linux benchmark binaries and write paired process CPU and elapsed times."""

import argparse
import csv
import os
from pathlib import Path
import random
from statistics import median
import subprocess
import sys

MODES = ["base", "off", "off-sampled", "clock", "clock-sampled", "timed", "mixed"]


def summarize(samples, output):
    with output.open("w", newline="") as file:
        writer = csv.writer(file)
        writer.writerow(["path", "hz", "entities", "mode", "reference", "metric",
                         "median", "paired-median-percent", "higher", "rounds"])
        for case, modes in samples.items():
            for mode, reference in [("off", "base"), ("off-sampled", "off"), ("clock", "off"),
                                    ("timed", "base"), ("timed", "clock-sampled"), ("mixed", "timed")]:
                for metric in ("cpu-ns/op", "ns/op"):
                    values = [row[metric] for row in modes[mode]]
                    ratios = [v / r[metric] for v, r in zip(values, modes[reference], strict=True)]
                    writer.writerow([*case, mode, reference, metric, median(values),
                                     round((median(ratios) - 1) * 100, 2),
                                     sum(r > 1 for r in ratios), len(ratios)])


def run(args):
    env = dict(os.environ, GOLEM_ACK_TICKS=str(args.ack_ticks),
               GOLEM_SPARSE=str(int(args.sparse)), GOLEM_OVERSIZED=str(int(args.oversized)),
               GOLEM_LOSS_PERCENT=str(args.loss_percent), GOLEM_REPORT_LATENCY="0")
    suffix = "-padding" if args.oversized or args.oversized_field else ""
    writer = csv.writer(sys.stdout)
    rng = random.Random(args.seed)
    samples = {}
    metrics = None
    for iteration in range(args.rounds):
        order = MODES.copy()
        rng.shuffle(order)
        for position, mode in enumerate(order):
            output = subprocess.check_output([
                "taskset", "-c", str(args.cpu), str(args.bin_dir.resolve() / (mode + suffix)),
                "-test.run=^$", "-test.bench=" + args.bench, "-test.cpu=1",
                "-test.benchmem", "-test.benchtime=" + str(args.reports) + "x",
            ], env=env, text=True)
            rows = [line.split() for line in output.splitlines() if line.startswith("BenchmarkGenerated/")]
            if not rows:
                raise ValueError(f"No matching cases for {mode}")
            for row in rows:
                _, path, hz, n = row[0].split("/")
                if metrics is None:
                    metrics = row[3::2]
                    writer.writerow(["round", "order", "mode", "path", "hz", "entities", "reports",
                                     "schema", "ack-ticks", "sparse", "oversized", "loss-target-%", *metrics])
                if metrics != row[3::2] or int(row[1]) != args.reports:
                    raise ValueError(f"Inconsistent benchmark output: {row}")
                case = path, hz[:-2], n
                writer.writerow([iteration, position, mode, *case, row[1],
                                 "bytes" if suffix else "scalar", args.ack_ticks, args.sparse,
                                 args.oversized, args.loss_percent, *row[2::2]])
                samples.setdefault(case, {}).setdefault(mode, []).append(dict(zip(metrics, map(float, row[2::2]), strict=True)))
            sys.stdout.flush()
    if args.summary:
        summarize(samples, args.summary)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("bin_dir", type=Path)
    parser.add_argument("--cpu", type=int, default=2)
    parser.add_argument("--rounds", type=int, default=7)
    parser.add_argument("--seed", type=int, default=42, help="mode shuffle seed")
    parser.add_argument("--summary", type=Path, help="also save paired CPU and elapsed comparisons")
    parser.add_argument("--reports", type=int, default=2000)
    parser.add_argument("--bench", default="^BenchmarkGenerated$")
    parser.add_argument("--ack-ticks", type=int, default=0)
    parser.add_argument("--sparse", action="store_true")
    parser.add_argument("--oversized", action="store_true")
    parser.add_argument("--oversized-field", action="store_true", help="use bytes schema without forcing fallback")
    parser.add_argument("--loss-percent", type=float, default=0, help="datagram loss probability in all modes")
    args = parser.parse_args()
    if args.rounds < 1 or args.reports < 1 or not 0 <= args.loss_percent <= 100 or not 0 <= args.ack_ticks <= 60:
        parser.error("require positive rounds and reports, loss 0..100 and ACK ticks 0..60")
    run(args)
