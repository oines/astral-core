"""Aggregate the JSONL samples produced by the isolated Darwin runner."""

import csv
import json
import math
import statistics
import sys
from pathlib import Path


def summarize(directory):
    output = csv.writer(sys.stdout, delimiter="\t", lineterminator="\n")
    output.writerow(
        "store phase count p50_us p95_us avg_cpu_us avg_alloc_B live_B peakRSS_B "
        "data_B wal_B read_B write_B pg_cpu_us pg_rss_B pg_read_B pg_write_B "
        "avg_sent_B avg_received_B avg_exchanges payloads refs".split()
    )
    for store in sys.argv[2:] or ("ref", "now", "pg"):
        trials = []
        for filename in sorted(directory.glob("final." + store + "[0-9]*")):
            trials.append([json.loads(line) for line in filename.read_text().splitlines()])
        if len(trials) != 5 or any(len(trial) != 148 for trial in trials):
            raise ValueError(f"{store}: expected five complete trials")
        for phase in dict.fromkeys(row["Phase"] for row in trials[0]):
            groups = [[r for r in trial if r["Phase"] == phase] for trial in trials]
            samples = [r for group in groups for r in group]

            def average(key, scale=1):
                return round(statistics.mean(r[key] for r in samples) / scale)

            def total(key):
                return round(sum(r[key] for r in samples) / len(trials))

            def last(key):
                return statistics.median(group[-1][key] for group in groups)

            def percentile(p):
                ordered = sorted(r["Wall"] for r in samples)
                return round(ordered[math.ceil(len(ordered) * p) - 1] / 1000)

            output.writerow([
                store, phase, len(samples), percentile(.5), percentile(.95),
                average("CPU", 1000), average("Allocated"), last("Live"),
                max(r["PeakRSS"] for r in samples), last("Data"), last("WAL"),
                total("Read"), total("Written"), average("BackendCPU", 1000),
                max(r["BackendRSS"] for r in samples), total("BackendRead"),
                total("BackendWritten"), average("Sent"), average("Received"),
                round(statistics.mean(r["Exchanges"] for r in samples), 2),
                last("Payloads"), last("References"),
            ])


if __name__ == "__main__":
    summarize(Path(sys.argv[1]))
