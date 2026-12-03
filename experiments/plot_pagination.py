#!/usr/bin/env python3
"""Validate pagination JSONL and produce summary tables and scientific figures."""

import argparse
import csv
import json
import statistics
from pathlib import Path

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt
from matplotlib.ticker import FuncFormatter

from plot_indexing import plan_nodes, save, stats, verify_samples

METHODS = ["offset", "keyset"]
ROLES = ["hot", "median", "quiet"]
COLORS = ["#d78a25", "#176d80"]


def depths(count):
    return sorted({0} | {d for d in [50, 500, 5000, 50000, 100000, 250000,
                                   count // 2 // 50 * 50, count * 9 // 10 // 50 * 50,
                                   (count - 50) // 50 * 50] if 0 < d <= count - 50})


def aggregate(path):
    records = [json.loads(line) for line in path.read_text().splitlines() if line.strip()]
    if not records or records[0].get("experiment") != "pagination" or records[-1].get("type") != "complete":
        raise ValueError("Expected a complete pagination run")
    header = records[0]
    options = header["options"]
    datasets = {r["dataset"]["database"]: r["dataset"] for r in records if r["type"] == "dataset"}
    cases = [r for r in records if r["type"] == "case"]
    expected = {(d, r) for d in header["sources"] for r in range(1, options["rounds"] + 1)}
    actual = [(c["dataset"], c["round"]) for c in cases]
    if len(actual) != len(expected) or set(actual) != expected or records[-1]["cases"] != len(expected):
        raise ValueError("Missing or duplicate dataset/round")
    references = {}
    for case in cases:
        source = datasets[case["dataset"]]
        if case["messages_before_after"] != source["messages"]:
            raise ValueError("Clone row count mismatch")
        channels = {w["name"].removeprefix("recent_"): w for w in source["read_workloads"] if w["name"].startswith("recent_")}
        expected_pages = {(role, d) for role in ROLES for d in depths(channels[role]["channel_messages"])}
        actual_pages = [(p["role"], p["depth_rows_skipped"]) for p in case["pages"]]
        if len(actual_pages) != len(expected_pages) or set(actual_pages) != expected_pages:
            raise ValueError("Missing or duplicate page depth/channel")
        for page in case["pages"]:
            channel = channels[page["role"]]
            if page["channel_id"] != channel["channel_id"] or page["channel_messages"] != channel["channel_messages"]:
                raise ValueError("Channel metadata mismatch")
            ids = page["expected_ids"]
            if len(ids) != min(50, channel["channel_messages"]) or len(ids) != len(set(ids)):
                raise ValueError("Expected distinct IDs for one complete page")
            if page["depth_rows_skipped"] > 0 and page["cursor_message_id"] in ids:
                raise ValueError("Cursor incorrectly included in page")
            key = (case["dataset"], page["role"], page["depth_rows_skipped"])
            reference = (ids, page["cursor_created_at"], page["cursor_message_id"])
            if key in references and references[key] != reference:
                raise ValueError("Page ordering/cursor changed across rounds")
            references[key] = reference
        expected_reads = {(role, d, method) for role, d in expected_pages for method in METHODS}
        actual_reads = [(r["role"], r["depth_rows_skipped"], r["method"]) for r in case["reads"]]
        if len(actual_reads) != len(expected_reads) or set(actual_reads) != expected_reads:
            raise ValueError("Missing or duplicate paired measurement")
        for read in case["reads"]:
            verify_samples(read, options["read_trials"])
            if read["explain_analyze_buffers"][0]["Plan"]["Actual Rows"] != min(50, channels[read["role"]]["channel_messages"]):
                raise ValueError("EXPLAIN returned incorrect row count")
    result = {"run": header, "matplotlib_version": matplotlib.__version__, "groups": []}
    for database in header["sources"]:
        rounds = sorted([c for c in cases if c["dataset"] == database], key=lambda c: c["round"])
        pages = sorted(rounds[0]["pages"], key=lambda p: (ROLES.index(p["role"]), p["depth_rows_skipped"]))
        for page in pages:
            role, depth = page["role"], page["depth_rows_skipped"]
            group = {"dataset": database, "messages": datasets[database]["messages"], "role": role,
                     "channel_id": page["channel_id"], "channel_messages": page["channel_messages"],
                     "depth_rows_skipped": depth, "page_number": depth // 50 + 1, "methods": {}}
            group["cursor_lookup_ms_by_round_excluded"] = [next(p["cursor_lookup_ms_excluded"] for p in c["pages"]
                                                               if p["role"] == role and p["depth_rows_skipped"] == depth) for c in rounds]
            for method in METHODS:
                observations = [next(r for r in c["reads"] if r["role"] == role and r["depth_rows_skipped"] == depth
                                     and r["method"] == method) for c in rounds]
                pooled = stats([x for r in observations for x in r["samples_ms"]])
                pooled["round_means_ms"] = [r["stats"]["mean_ms"] for r in observations]
                pooled["round_p95_ms"] = [r["stats"]["p95_ms"] for r in observations]
                plans = [r["explain_analyze_buffers"][0] for r in observations]
                pooled["explain_execution_ms"] = [p["Execution Time"] for p in plans]
                pooled["plan_nodes"] = sorted(set().union(*(plan_nodes(p["Plan"]) for p in plans)))
                pooled["root_shared_hits"] = [p["Plan"].get("Shared Hit Blocks", 0) for p in plans]
                pooled["root_shared_reads"] = [p["Plan"].get("Shared Read Blocks", 0) for p in plans]
                group["methods"][method] = pooled
            group["offset_over_keyset_mean_ratio"] = group["methods"]["offset"]["mean_ms"] / group["methods"]["keyset"]["mean_ms"]
            result["groups"].append(group)
    return result


def render(result, out):
    datasets = result["run"]["sources"]
    plt.rcParams.update({"font.size": 10, "axes.titlesize": 11, "svg.fonttype": "none"})
    for metric, name in [("mean_ms", "pagination-mean"), ("p95_ms", "pagination-p95")]:
        fig, axes = plt.subplots(len(datasets), 3, figsize=(12, 3.8 * len(datasets)), squeeze=False)
        for di, database in enumerate(datasets):
            for ri, role in enumerate(ROLES):
                groups = sorted([g for g in result["groups"] if g["dataset"] == database and g["role"] == role], key=lambda g: g["depth_rows_skipped"])
                ax = axes[di][ri]
                for method, color in zip(METHODS, COLORS):
                    x = [g["depth_rows_skipped"] for g in groups]
                    y = [g["methods"][method][metric] for g in groups]
                    spreads = [g["methods"][method]["round_means_ms" if metric == "mean_ms" else "round_p95_ms"] for g in groups]
                    ax.plot(x, y, marker="o", markersize=4, color=color, label=method.upper() if method == "offset" else "Keyset")
                    ax.fill_between(x, [min(s) for s in spreads], [max(s) for s in spreads], color=color, alpha=.15)
                last_depth = groups[-1]["depth_rows_skipped"]
                if last_depth > 500:
                    ax.set_xscale("symlog", linthresh=50)
                    ax.set_xticks([0] + [d for d in [500, 5000, 50000, 500000] if d < last_depth] + [last_depth])
                    ax.set_xlabel("Rows skipped (symlog; linear 0–50)")
                else:
                    ax.set_xticks([g["depth_rows_skipped"] for g in groups])
                    ax.set_xlabel("Rows skipped (linear scale)")
                ax.xaxis.set_major_formatter(FuncFormatter(lambda value, _: f"{value / 1000:g}k" if value >= 1000 else f"{value:.0f}"))
                ax.set_ylim(bottom=0)
                ax.set_title(f"{groups[0]['messages']:,} total | {role}\nChannel {groups[0]['channel_id']}: {groups[0]['channel_messages']:,} messages")
                ax.set_ylabel(f"{'Mean' if metric == 'mean_ms' else 'p95'} client latency (ms)")
                ax.spines[["top", "right"]].set_visible(False)
                ax.grid(alpha=.2)
        handles, labels = axes[0][0].get_legend_handles_labels()
        fig.legend(handles, labels, loc="upper center", ncol=2)
        fig.text(.5, .012, "Same composite index, same 50 rows; warmed reads; cursor setup excluded. Bands: observed round range, not confidence intervals.", ha="center", fontsize=9)
        fig.tight_layout(rect=(0, .04, 1, .94))
        save(fig, out, name)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("raw", type=Path)
    parser.add_argument("--out", type=Path, default=Path("experiments/pagination"))
    args = parser.parse_args()
    result = aggregate(args.raw)
    args.out.mkdir(parents=True, exist_ok=True)
    (args.out / "summary.json").write_text(json.dumps(result, indent=2) + "\n")
    with (args.out / "summary.csv").open("w", newline="") as stream:
        writer = csv.writer(stream, lineterminator="\n")
        writer.writerow(["dataset", "role", "channel_id", "channel_messages", "depth_rows_skipped", "page_number", "method", "count", "mean_ms", "p50_ms", "p95_ms", "explain_execution_mean_ms", "cursor_lookup_mean_ms_excluded"])
        for group in result["groups"]:
            for method, values in group["methods"].items():
                writer.writerow([group[k] for k in ["dataset", "role", "channel_id", "channel_messages", "depth_rows_skipped", "page_number"]]
                                + [method, values["count"], values["mean_ms"], values["p50_ms"], values["p95_ms"],
                                   statistics.mean(values["explain_execution_ms"]), statistics.mean(group["cursor_lookup_ms_by_round_excluded"])])
    render(result, args.out)
    print(f"Validated complete run; wrote summary.json, summary.csv and two PNG/SVG figures to {args.out}")


if __name__ == "__main__":
    main()
