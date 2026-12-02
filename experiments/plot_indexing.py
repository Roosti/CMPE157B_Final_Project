"""Validate raw indexing JSONL, aggregate observations, and render report figures."""

import argparse
import csv
import json
import math
import statistics
from pathlib import Path

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt

CONFIGS = ["baseline", "channel", "history"]
LABELS = ["Baseline", "Channel index", "History index"]
COLORS = ["#64748b", "#d78a25", "#176d80"]


def stats(values):
    if not values or any(not math.isfinite(x) or x <= 0 for x in values):
        raise ValueError("Expected positive finite latency observations")
    ordered = sorted(values)
    return {
        "count": len(values),
        "mean_ms": statistics.mean(values),
        "p50_ms": ordered[math.ceil(0.50 * len(values)) - 1],
        "p95_ms": ordered[math.ceil(0.95 * len(values)) - 1],
    }


def verify_samples(record, expected):
    measured = stats(record["samples_ms"])
    if measured["count"] != expected:
        raise ValueError("Incorrect raw sample count")
    for key, value in measured.items():
        if not math.isclose(value, record["stats"][key], rel_tol=1e-9, abs_tol=1e-12):
            raise ValueError(f"Go and Python statistics disagree for {key}")


def plan_nodes(node):
    name = node["Node Type"]
    if "Index Name" in node:
        name += f" [{node['Index Name']}]"
    result = {name}
    for child in node.get("Plans", []):
        result.update(plan_nodes(child))
    return result


def aggregate(path):
    records = [json.loads(line) for line in path.read_text().splitlines() if line.strip()]
    if not records or records[0].get("type") != "run" or records[-1].get("type") != "complete":
        raise ValueError("Raw run is incomplete; do not plot partial experiments")
    header = records[0]
    options = header["options"]
    datasets = {r["dataset"]["database"]: r["dataset"] for r in records if r["type"] == "dataset"}
    cases = [r["result"] for r in records if r["type"] == "case"]
    expected = {(d, r, c) for d in header["sources"] for r in range(1, options["rounds"] + 1) for c in CONFIGS}
    actual = [(c["dataset"], c["round"], c["configuration"]) for c in cases]
    if len(actual) != len(expected) or set(actual) != expected or records[-1]["cases"] != len(expected):
        raise ValueError("Missing or duplicate dataset/configuration/round")
    for case in cases:
        source = datasets[case["dataset"]]
        if case["original_messages"] != source["messages"]:
            raise ValueError("Source row count changed")
        if {r["name"] for r in case["reads"]} != {r["name"] for r in source["read_workloads"]}:
            raise ValueError("Missing read workload")
        for read in case["reads"]:
            verify_samples(read, options["read_trials"])
        write = case["writes"]
        verify_samples(write, options["write_trials"])
        if write["rows_before"] != source["messages"] or write["rows_after"] - write["rows_before"] != options["write_warmup"] + options["write_trials"]:
            raise ValueError("Committed insert count mismatch")
        if not math.isclose(write["committed_per_second"], options["write_trials"] / write["measured_loop_seconds"], rel_tol=1e-9):
            raise ValueError("Incorrect committed throughput")
    result = {"run": header, "datasets": datasets, "matplotlib_version": matplotlib.__version__, "groups": []}
    for database in header["sources"]:
        for config in CONFIGS:
            group = sorted([c for c in cases if c["dataset"] == database and c["configuration"] == config], key=lambda c: c["round"])
            reads = {}
            for workload in datasets[database]["read_workloads"]:
                observations = [next(r for r in c["reads"] if r["name"] == workload["name"]) for c in group]
                pooled = stats([x for r in observations for x in r["samples_ms"]])
                pooled["round_means_ms"] = [r["stats"]["mean_ms"] for r in observations]
                pooled["round_p95_ms"] = [r["stats"]["p95_ms"] for r in observations]
                pooled["explain_execution_ms"] = [r["explain_analyze_buffers"][0]["Execution Time"] for r in observations]
                pooled["plan_nodes"] = sorted(set().union(*(plan_nodes(r["explain_analyze_buffers"][0]["Plan"]) for r in observations)))
                pooled["returned_rows"] = len(workload["expected_ids"])
                reads[workload["name"]] = pooled
            write = stats([x for c in group for x in c["writes"]["samples_ms"]])
            write["round_means_ms"] = [c["writes"]["stats"]["mean_ms"] for c in group]
            write["round_p95_ms"] = [c["writes"]["stats"]["p95_ms"] for c in group]
            write["round_committed_tps"] = [c["writes"]["committed_per_second"] for c in group]
            write["committed_tps"] = write["count"] / sum(c["writes"]["measured_loop_seconds"] for c in group)
            result["groups"].append({
                "dataset": database, "messages": datasets[database]["messages"], "configuration": config,
                "reads": reads, "writes": write,
                "index_bytes_by_round": [c["added_index_bytes_before_writes"] for c in group],
                "index_build_ms_by_round": [c["index_build_ms"] for c in group],
            })
    return result


def save(fig, out, name):
    fig.savefig(out / f"{name}.png", dpi=220, facecolor="white")
    fig.savefig(out / f"{name}.svg", facecolor="white")
    plt.close(fig)


def bars(ax, values, spreads, categories, log=False):
    for ci, (label, color) in enumerate(zip(LABELS, COLORS)):
        heights = values[ci]
        error = [[max(0, v - min(s)) for v, s in zip(heights, spreads[ci])],
                 [max(0, max(s) - v) for v, s in zip(heights, spreads[ci])]]
        positions = [i + (ci - 1) * 0.25 for i in range(len(categories))]
        ax.bar(positions, heights, width=0.23, label=label, color=color, yerr=error, capsize=3)
    ax.set_xticks(range(len(categories)), categories)
    ax.spines[["top", "right"]].set_visible(False)
    ax.grid(axis="y", alpha=0.2)
    ax.set_axisbelow(True)
    if log:
        ax.set_yscale("log")


def render(result, out):
    groups = {(g["dataset"], g["configuration"]): g for g in result["groups"]}
    datasets = result["run"]["sources"]
    plt.rcParams.update({"font.size": 11, "axes.titlesize": 11, "svg.fonttype": "none"})
    for metric, name in [("mean_ms", "read-mean"), ("p95_ms", "read-p95")]:
        fig, axes = plt.subplots(len(datasets), 2, figsize=(8.5, 3.5 * len(datasets) + 0.7), squeeze=False)
        for di, database in enumerate(datasets):
            for wi, workload in enumerate(["recent", "range"]):
                values = [[groups[database, c]["reads"][f"{workload}_{role}"][metric] for role in ["hot", "median", "quiet"]] for c in CONFIGS]
                spread_key = "round_means_ms" if metric == "mean_ms" else "round_p95_ms"
                spreads = [[groups[database, c]["reads"][f"{workload}_{role}"][spread_key] for role in ["hot", "median", "quiet"]] for c in CONFIGS]
                ax = axes[di][wi]
                bars(ax, values, spreads, ["Hot", "Median", "Quiet"], log=True)
                ax.set_title(f"{result['datasets'][database]['messages']:,} messages | {workload} history")
                ax.set_ylabel(f"{'Mean' if metric == 'mean_ms' else 'p95'} client latency (ms, log scale)")
        handles, labels = axes[0][0].get_legend_handles_labels()
        fig.legend(handles, labels, loc="upper center", ncol=3)
        fig.text(0.5, 0.01, "Warm workload; up to 50 rows. Whiskers: observed round range, not confidence intervals.", ha="center", fontsize=9)
        fig.tight_layout(rect=(0, 0.045, 1, 0.94))
        save(fig, out, name)
    fig, axes = plt.subplots(1, 3, figsize=(9, 4.5))
    for ax, metric, spread, label in zip(axes, ["mean_ms", "p95_ms", "committed_tps"],
                                       ["round_means_ms", "round_p95_ms", "round_committed_tps"],
                                       ["Mean insert latency (ms)", "p95 insert latency (ms)", "Committed inserts / second"]):
        values = [[groups[d, c]["writes"][metric] for d in datasets] for c in CONFIGS]
        spreads = [[groups[d, c]["writes"][spread] for d in datasets] for c in CONFIGS]
        bars(ax, values, spreads, [f"{result['datasets'][d]['messages']:,}" for d in datasets])
        ax.set_ylabel(label)
        ax.set_xlabel("Original dataset size")
    handles, labels = axes[0].get_legend_handles_labels()
    fig.legend(handles, labels, loc="upper center", ncol=3)
    fig.text(0.5, 0.01, "Sequential durable commits on fresh clones; whiskers show observed round range.", ha="center", fontsize=9)
    fig.tight_layout(rect=(0, 0.05, 1, 0.91))
    save(fig, out, "write-costs")
    fig, ax = plt.subplots(figsize=(8, 4))
    values = [[statistics.mean(groups[d, c]["index_bytes_by_round"]) / 1024**2 for d in datasets] for c in CONFIGS]
    spreads = [[[x / 1024**2 for x in groups[d, c]["index_bytes_by_round"]] for d in datasets] for c in CONFIGS]
    bars(ax, values, spreads, [f"{result['datasets'][d]['messages']:,}" for d in datasets])
    ax.set_ylabel("Added index storage before writes (MiB)")
    ax.set_xlabel("Original dataset size; baseline adds no index")
    ax.legend()
    fig.tight_layout()
    save(fig, out, "index-storage")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("raw", type=Path)
    parser.add_argument("--out", type=Path, default=Path("experiments/indexing"))
    args = parser.parse_args()
    result = aggregate(args.raw)
    args.out.mkdir(parents=True, exist_ok=True)
    (args.out / "summary.json").write_text(json.dumps(result, indent=2) + "\n")
    with (args.out / "summary.csv").open("w", newline="") as stream:
        writer = csv.writer(stream, lineterminator="\n")
        writer.writerow(["dataset", "configuration", "workload", "count", "mean_ms", "p50_ms", "p95_ms", "committed_tps", "added_index_bytes", "explain_execution_mean_ms"])
        for group in result["groups"]:
            for name, values in list(group["reads"].items()) + [("insert", group["writes"])]:
                writer.writerow([group["dataset"], group["configuration"], name, values["count"], values["mean_ms"], values["p50_ms"], values["p95_ms"],
                                 values.get("committed_tps", ""), statistics.mean(group["index_bytes_by_round"]),
                                 statistics.mean(values["explain_execution_ms"]) if "explain_execution_ms" in values else ""])
    render(result, args.out)
    print(f"Validated complete run; wrote summary.json, summary.csv, and four PNG/SVG figures to {args.out}")


if __name__ == "__main__":
    main()
