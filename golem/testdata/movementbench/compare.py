"""Rotate prebuilt Linux benchmark binaries and write paired process CPU and elapsed times."""

import argparse
import csv
import os
from pathlib import Path
import subprocess
import sys

MODES = ["base", "off", "off-sampled", "clock", "clock-sampled", "timed", "mixed"]


def run(args):
    env = dict(os.environ, GOLEM_ACK_TICKS=str(args.ack_ticks),
               GOLEM_SPARSE=str(int(args.sparse)), GOLEM_OVERSIZED=str(int(args.oversized)),
               GOLEM_REPORT_LATENCY="0")
    writer = csv.writer(sys.stdout)
    for iteration in range(args.rounds):
        offset = iteration % len(MODES)
        for mode in MODES[offset:] + MODES[:offset]:
            output = subprocess.check_output([
                "taskset", "-c", str(args.cpu), str(args.bin_dir.resolve() / mode),
                "-test.run=^$", "-test.bench=" + args.bench, "-test.cpu=1",
                "-test.benchmem", "-test.benchtime=" + str(args.reports) + "x",
            ], env=env, text=True)
            rows = [line.split() for line in output.splitlines() if line.startswith("BenchmarkGenerated/")]
            if not rows:
                raise ValueError(f"No matching cases for {mode}")
            for row in rows:
                _, path, hz, n = row[0].split("/")
                if iteration == 0 and mode == MODES[0] and row is rows[0]:
                    writer.writerow(["round", "mode", "path", "hz", "entities", "reports", *row[3::2]])
                writer.writerow([iteration, mode, path, hz[:-2], n, row[1], *row[2::2]])
            sys.stdout.flush()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("bin_dir", type=Path)
    parser.add_argument("--cpu", type=int, default=2)
    parser.add_argument("--rounds", type=int, default=7)
    parser.add_argument("--reports", type=int, default=2000)
    parser.add_argument("--bench", default="^BenchmarkGenerated$")
    parser.add_argument("--ack-ticks", type=int, default=0)
    parser.add_argument("--sparse", action="store_true")
    parser.add_argument("--oversized", action="store_true")
    run(parser.parse_args())
