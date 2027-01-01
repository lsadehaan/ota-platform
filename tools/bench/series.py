#!/usr/bin/env python3
"""What the processes of a benchmark used over time: results of sms.py and a Prometheus, to CSV.

  series.py --prometheus http://127.0.0.1:9090 --results results --out data --server engine=10.0.0.1:9100 \\
            --process engine=ota-engine --process tls=scp81-tlsd --process postgres=postgres \\
            --unit simulator=/system.slice/bipcard.service

--process NAME=CONTAINER and --unit NAME=CGROUP name the processes in the output; several with one NAME are added up.
--server NAME=INSTANCE are the node_exporters. Prometheus has cadvisor, node_exporter and postgres_exporter.
Writes runs.csv (one row per run, with averages and peaks) and series.csv (one row per run and step).
Rates are over 45 s, so the first steps of a run are lower than its load: averages start after 30 s. Python standard library only.
"""
import argparse
import csv
import glob
import json
import os
import urllib.parse
import urllib.request

MB = 1e6
DISK = "sd[a-z]+|vd[a-z]+|xvd[a-z]+|nvme[0-9]+n[0-9]+"  # whole disks, no partitions
NET = "e(n|th).*"  # network cards, no tunnels or bridges


def ranges(a, q, t0, t1):
    u = a.prometheus + "/api/v1/query_range?" + urllib.parse.urlencode({"query": q, "start": t0, "end": t1, "step": a.step})
    with urllib.request.urlopen(u, timeout=60) as r:
        return [(x["metric"], {round(float(t)): float(v) for t, v in x["values"]}) for x in json.load(r)["data"]["result"]]


def added(rows):
    out = {}
    for _, vals in rows:
        for t, v in vals.items():
            out[t] = out.get(t, 0) + v
    return out


def cgroup(a, metric, sel, t0, t1, rate):
    """One container can have had several lives: each step takes the one that started last."""
    q = f"rate({metric}{sel}[45s])" if rate else metric + sel
    born = {(m["id"], t): b for m, v in ranges(a, f"container_start_time_seconds{sel}", t0, t1) for t, b in v.items()}
    best = {}
    for m, vals in ranges(a, q, t0, t1):
        key = (m.get("instance"), m.get("name") or m["id"], m.get("cpu"))
        for t, v in vals.items():
            b = born.get((m["id"], t), 0)
            if b >= best.get((key, t), (-1, 0))[0]:
                best[key, t] = (b, v)
    out = {}
    for (_, t), (_, v) in best.items():
        out[t] = out.get(t, 0) + v
    return out


def columns(a, t0, t1):
    c = {}
    for kind, items in (("name", a.process), ("id", a.unit)):
        for name, what in items:
            sel = f'{{{kind}="{what}"}}'
            for col, metric, rate, unit in ((f"cpu_{name}", "container_cpu_usage_seconds_total", True, 1),
                                            (f"rss_mb_{name}", "container_memory_rss", False, MB)):
                for t, v in cgroup(a, metric, sel, t0, t1, rate).items():
                    c.setdefault(col, {})[t] = c.get(col, {}).get(t, 0) + v / unit
    for name, inst in a.server:
        i = f'instance="{inst}"'
        for col, q, unit in (
                (f"cpu_host_{name}", f'sum(rate(node_cpu_seconds_total{{{i},mode!~"idle|iowait|steal"}}[45s]))', 1),
                (f"iowait_{name}", f'sum(rate(node_cpu_seconds_total{{{i},mode="iowait"}}[45s]))', 1),
                (f"steal_{name}", f'sum(rate(node_cpu_seconds_total{{{i},mode="steal"}}[45s]))', 1),
                (f"mem_used_mb_{name}", f"node_memory_MemTotal_bytes{{{i}}} - node_memory_MemAvailable_bytes{{{i}}}", MB),
                (f"disk_write_mb_s_{name}", f'sum(rate(node_disk_written_bytes_total{{{i},device=~"{DISK}"}}[45s]))', MB),
                (f"disk_busy_{name}", f'max(rate(node_disk_io_time_seconds_total{{{i},device=~"{DISK}"}}[45s]))', 1),
                (f"net_out_mb_s_{name}", f'sum(rate(node_network_transmit_bytes_total{{{i},device=~"{NET}"}}[45s]))', MB),
                (f"net_in_mb_s_{name}", f'sum(rate(node_network_receive_bytes_total{{{i},device=~"{NET}"}}[45s]))', MB)):
            c[col] = {t: v / unit for t, v in added(ranges(a, q, t0, t1)).items()}
    d = f'datname="{a.database}"'
    c["db_size_mb"] = {t: v / MB for t, v in added(ranges(a, f"pg_database_size_bytes{{{d}}}", t0, t1)).items()}
    c["pg_connections"] = added(ranges(a, f"sum(pg_stat_activity_count{{{d}}})", t0, t1))
    c["pg_active"] = added(ranges(a, f'sum(pg_stat_activity_count{{{d},state="active"}})', t0, t1))
    c["pg_commits_s"] = added(ranges(a, f"rate(pg_stat_database_xact_commit{{{d}}}[45s])", t0, t1))
    return c


def main():
    def pair(s):
        k, v = s.split("=", 1)
        return k, v
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--prometheus", default="http://127.0.0.1:9090")
    ap.add_argument("--results", default="results")
    ap.add_argument("--out", default=".")
    ap.add_argument("--process", type=pair, action="append", default=[])
    ap.add_argument("--unit", type=pair, action="append", default=[])
    ap.add_argument("--server", type=pair, action="append", default=[])
    ap.add_argument("--database", default="ota")
    ap.add_argument("--step", type=int, default=15)
    a = ap.parse_args()
    runs, series = [], []
    results = []
    for p in glob.glob(a.results + "/*.json"):
        with open(p, encoding="utf-8") as f:
            results.append(json.load(f))
    for r in sorted(results, key=lambda r: r["started"]):
        db, args, t0 = r["db"], r["args"], r["started"]
        end = t0 + r["wall_s"]
        cols = columns(a, int(t0), int(end))
        row = {"run": r["label"], "started": int(t0), "channel": "bip" if args["bip"] else "sms", "cards": db["cards"],
               "commands_per_card": args["commands"], "sms_per_command": 0 if args["bip"] else args["fill"], "content_bytes": r["content_bytes"],
               "cap_sms_s": args["throttle"] or "", "sms_per_card": r["sms_per_card"], "sms_s": r["sms_per_s"], "cards_s": r["cards_per_s"],
               "campaign_s": round(db["seconds"], 1), "p50_s": db["p50_s"], "p95_s": db["p95_s"], "p99_s": db["p99_s"],
               "completed": r["stats"]["completed"], "failed": r["stats"]["failed"], "unknown": r["stats"]["unknown"],
               "host_cpu_ms_per_sms": r["host_cpu_ms_per_sms"], "host_cpu_ms_per_card": r["host_cpu_ms_per_card"]}
        for col, vals in sorted(cols.items()):
            if not vals:
                continue
            v = [x for t, x in vals.items() if t >= t0 + 30] or list(vals.values())
            row[col + "_avg"], row[col + "_max"] = round(sum(v) / len(v), 2), round(max(vals.values()), 2)
        size = list(cols["db_size_mb"].values())
        row["db_growth_mb"] = round(size[-1] - size[0], 1) if size else ""
        runs.append(row)
        for t in sorted({t for vals in cols.values() for t in vals}):
            done = next((x for x in reversed(r["timeline"]) if x[0] <= t - t0), [0, 0, 0, 0, 0])
            series.append({"run": r["label"], "t_s": round(t - t0), "completed": done[1], "failed": done[2], "unknown": done[3], "in_progress": done[4],
                           **{col: round(vals[t], 3) for col, vals in sorted(cols.items()) if t in vals}})
    os.makedirs(a.out, exist_ok=True)
    for name, rows in (("runs", runs), ("series", series)):
        head = list(dict.fromkeys(k for r in rows for k in r))
        with open(f"{a.out}/{name}.csv", "w", encoding="utf-8", newline="") as f:
            w = csv.DictWriter(f, head, restval="", lineterminator="\n")
            w.writeheader()
            w.writerows(rows)
        print(f"{name}.csv: {len(rows)} rows, {len(head)} columns")


if __name__ == "__main__":
    main()
