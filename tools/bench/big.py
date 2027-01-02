#!/usr/bin/env python3
"""One large campaign: import, start, memory, speed from the start to the end, and an engine that dies in the middle.

    big.py --bin bin --cards 5000000 --por-cards 1000000

Runs, one after the other in one database that keeps growing:

    import    the cards, in files of 50,000
    whole     a campaign over all cards, one command without PoR, one engine
    takeover  the same with two engines; one is killed when half of the cards are done, the other goes on alone
    por       a campaign over --por-cards cards that answer with an SMS

Every 10 s it notes the progress, how long the campaign page waits, CPU and memory of each process, and the disk, network and
database size (<work>/results/big-series.csv, also for the import). After each campaign it compares the cards' own record with the engine's, like bench.py. Results go to
<work>/results/big.json. Needs about 60 GB of disk for 5 million cards, and what bench.py needs. See README.md.
"""
import argparse
import csv
import json
import os
import pathlib
import shutil
import subprocess
import sys
import threading
import time

import bench


def memory(name):
    """MB: what the processes hold (anon), shared memory (Postgres' buffers), and the peak of all with the file cache"""
    cid = subprocess.run(["docker", "inspect", "-f", "{{.Id}}", name], capture_output=True, text=True).stdout.strip()
    d = pathlib.Path(f"/sys/fs/cgroup/system.slice/docker-{cid}.scope")
    if not cid or not d.is_dir():
        return None
    st = dict(ln.split() for ln in (d / "memory.stat").read_text().splitlines())
    return {"anon": int(st["anon"]) >> 20, "shmem": int(st["shmem"]) >> 20}


def db_mb():
    return int(bench.psql("SELECT pg_database_size('ota') / 1000000"))


PROCESS = {"bench-engine-0": "engine", "bench-engine-1": "engine_2", "bench-postgres": "postgres", "bench-smsc": "simulator"}


def counters():
    """What only ever grows: seconds of CPU, and bytes"""
    c = {"t": time.time()}
    for container, name in PROCESS.items():
        cid = subprocess.run(["docker", "inspect", "-f", "{{.Id}}", container], capture_output=True, text=True).stdout.strip()
        f = pathlib.Path(f"/sys/fs/cgroup/system.slice/docker-{cid}.scope/cpu.stat")
        if cid and f.is_file():
            c["cpu_" + name, cid] = int(f.read_text().split()[1]) / 1e6
    tick = os.sysconf("SC_CLK_TCK")
    user, nice, system, _, iowait, irq, softirq, steal = (int(x) / tick for x in pathlib.Path("/proc/stat").read_text().split("\n")[0].split()[1:9])
    c |= {"cpu_host": user + nice + system + irq + softirq, "iowait": iowait, "steal": steal}
    # The whole disk of the server, and the loopback, where everything between the processes goes.
    for ln in pathlib.Path("/proc/diskstats").read_text().splitlines():
        f = ln.split()
        if f[2] in ("sda", "vda", "nvme0n1"):
            c |= {"disk_read_mb_s": int(f[5]) * 512 / 1e6, "disk_write_mb_s": int(f[9]) * 512 / 1e6, "disk_busy": int(f[12]) / 1000}
    for ln in pathlib.Path("/proc/net/dev").read_text().splitlines()[2:]:
        name, f = ln.split(":")
        if name.strip() == "lo":
            c["net_loopback_mb_s"] = int(f.split()[8]) / 1e6
    return c


class Record:
    """Rows over time: rates since the last row, and what is used now."""

    def __init__(self, run, rows, work):
        self.name, self.rows, self.work, self.last = run, rows, work, counters()
        self.start = self.last["t"]

    def row(self, done):
        now, last = counters(), self.last
        out = {"run": self.name, "t_s": round(now["t"] - self.start, 1), "cards_done": done}
        for k, v in now.items():
            if k != "t":  # a process that was started since counts from zero
                out[k[0] if isinstance(k, tuple) else k] = round((v - last.get(k, 0)) / (now["t"] - last["t"]), 3)
        for container, name in PROCESS.items():
            if m := memory(container):
                out["mem_mb_" + name] = m["anon"] + m["shmem"]
        info = {ln.split(":")[0]: int(ln.split()[1]) for ln in pathlib.Path("/proc/meminfo").read_text().splitlines()}
        out |= {"mem_used_mb": (info["MemTotal"] - info["MemAvailable"]) // 1024, "disk_used_mb": shutil.disk_usage(self.work).used // 1000000, "db_mb": db_mb()}
        self.rows.append(out)
        self.last = now


class Watch(threading.Thread):
    def __init__(self, names):
        super().__init__(daemon=True)
        self.names, self.stop, self.peak = names, threading.Event(), {}

    def run(self):
        while not self.stop.wait(1):
            for n in self.names:
                if m := memory(n):
                    p = self.peak.setdefault(n.removeprefix("bench-"), m)
                    for k in m:
                        p[k] = max(p[k], m[k])

    def end(self):
        self.stop.set()
        self.join()
        return self.peak


def do_import(a, rows):
    out, watch, record = {"files": []}, Watch(["bench-postgres", "bench-engine-0"]), Record("import", rows, a.work)
    watch.start()
    real, t0 = bench.call, time.time()

    def timed(*args, **kw):
        t = time.time()
        r = real(*args, **kw)
        if args[2] == "/api/v1/cards/import":
            out["files"].append(round(time.time() - t, 1))
            record.row(min(len(out["files"]) * 50000, a.cards))
            print("import", len(out["files"]) * 50000, out["files"][-1], file=sys.stderr, flush=True)
        return r

    bench.call = timed
    try:
        bench.import_cards(a.cards)
    finally:
        bench.call = real
    out |= {"seconds": round(time.time() - t0, 1), "cards_per_s": round(a.cards / (time.time() - t0)), "peak_mb": watch.end(), "db_mb": db_mb()}
    return out


def campaign(a, rows, label, run, cards, target, por, kill_at=None):
    names = ["bench-postgres", "bench-smsc"] + [f"bench-engine-{i}" for i in range(2)]
    app = bench.psql("SELECT id FROM applications")
    bench.psql(f"UPDATE applications SET {bench.POR[por]}")
    size = db_mb()
    watch = Watch(names)
    watch.start()
    tag = f"{run:06x}"
    t = time.time()
    c = bench.call(0, "POST", "/api/v1/campaigns", {"name": f"big-{label}", "max_attempts": 1,
                                                 "commands": bench.commands(app, tag, 1, por), **target}, timeout=3600)["data"]
    out = {"label": label, "cards": cards, "por": por, "create_s": round(time.time() - t, 1)}
    record, t = Record(label, rows, a.work), time.time()
    bench.call(0, "POST", f"/api/v1/campaigns/{c['id']}/start", timeout=3600)
    start = time.time()
    out["start_s"] = round(start - t, 1)
    def timed(what, path):
        t = time.time()
        got = bench.call(i, "GET", f"/api/v1/campaigns/{c['id']}/{path}", timeout=3600)
        out.setdefault("requests_s", {})[what] = round(time.time() - t, 2)
        print(label, what, out["requests_s"][what], file=sys.stderr, flush=True)
        return got

    # The interval of the samples is short at first: when does the first card end?
    i, samples, status, killed = 0, [], "running", None
    while status not in ("completed", "completed_with_errors", "failed"):
        if time.time() - start > a.timeout:
            sys.exit(f"{label}: not finished after {a.timeout} s: {samples[-1]}")
        time.sleep(0.5 if not samples or not samples[-1]["done"] else 10)
        t = time.time()
        d = bench.call(i, "GET", f"/api/v1/campaigns/{c['id']}")["data"]
        s, status = d["stats"], d["status"]
        samples.append({"s": round(t - start, 1), "done": s["completed"] + s["failed"] + s["unknown"], "page_ms": round((time.time() - t) * 1000),
                        "mb": {n.removeprefix("bench-"): m for n in names if (m := memory(n))}})
        record.row(samples[-1]["done"])
        print(label, json.dumps(record.rows[-1]), file=sys.stderr, flush=True)
        if "requests_s" not in out and samples[-1]["done"] > cards * 0.3:
            timed("card list while it runs", "cards")
        if kill_at and not killed and samples[-1]["done"] >= kill_at:
            bench.sh("docker", "kill", "-s", "KILL", "bench-engine-0")
            killed, i = time.time(), 1
            bench.shared([1])
            out["takeover"] = {"at_s": round(killed - start, 1), "cards_done": samples[-1]["done"], "other_has_all_groups_s": round(time.time() - killed, 1)}
    out |= {"status": status, "stats": d["stats"], "samples": samples, "peak_mb": watch.end()}
    time.sleep(10)
    out["db_mb"] = [size, db_mb()]
    timed("card list", "cards")
    timed("card list, last page", f"cards?page_size=100&page={cards // 100}")
    timed("failed cards", "cards?status=failed")
    out["exported_rows"] = timed("export", "results.csv").count(b"\n") - 1
    since = bench.psql(f"SELECT created_at FROM campaigns WHERE id = '{c['id']}'")
    # Cards that ended in each tenth of the time from the first SMS to the last end.
    out["tenths"] = bench.pjson(f"""WITH d AS (SELECT updated_at AS t FROM card_states WHERE campaign_id = '{c['id']}' AND updated_at >= '{since}' AND status IN {bench.FINAL}),
        b AS (SELECT (SELECT min(updated_at) FROM card_states WHERE campaign_id = '{c['id']}' AND updated_at >= '{since}' AND status = 'awaiting_dlr') AS a, max(t) AS z FROM d)
        SELECT json_agg(r ORDER BY n) FROM (SELECT n, round(count(*) / extract(epoch FROM max(z - a)) * 10) AS r
            FROM (SELECT least(9, floor(extract(epoch FROM t - a) / extract(epoch FROM z - a) * 10)) AS n, z, a FROM d, b) x GROUP BY n) y""")
    if killed:
        out["takeover"]["longest_gap_s"] = float(bench.psql(f"""SELECT round(max(g)::numeric, 1) FROM (
            SELECT extract(epoch FROM t - lag(t) OVER (ORDER BY t)) AS g FROM (SELECT DISTINCT date_trunc('milliseconds', updated_at) AS t FROM card_states
                WHERE campaign_id = '{c['id']}' AND updated_at >= '{since}' AND status IN {bench.FINAL}) x) y"""))
    out |= bench.measure(c["id"])
    print(label, json.dumps({k: v for k, v in out.items() if k != "samples"}), flush=True)
    out["simcard"], ok = bench.check_cards(c["id"], tag, 1)
    print(label, "cards", json.dumps(out["simcard"]), flush=True)
    if not ok or out["done"] != cards or out["stats"]["total"] != cards or out["exported_rows"] != cards:
        sys.exit(f"{label}: the cards did not do what the engine says")
    logs = subprocess.run("docker logs bench-engine-0 2>&1; docker logs bench-engine-1 2>&1", shell=True, capture_output=True, text=True).stdout
    out["errors"] = [ln[:500] for ln in logs.split("\n") if '"level":"error"' in ln][:50]
    print(label, "errors", len(out["errors"]), out["errors"][:3], flush=True)
    return out


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--bin", required=True, type=lambda p: str(pathlib.Path(p).resolve()))
    ap.add_argument("--work", default="/var/lib/ota-bench")
    ap.add_argument("--cards", type=int, default=5000000)
    ap.add_argument("--por-cards", type=int, default=1000000)
    ap.add_argument("--delay-ms", type=int, default=50, help="time from submit to receipt")
    ap.add_argument("--timeout", type=int, default=7200)
    ap.add_argument("--imported", action="store_true", help="go on with the cards and the database of an earlier run")
    ap.add_argument("--only", choices=["whole", "takeover", "por"], action="append", help="with --imported: only this campaign; repeat for more")
    ap.add_argument("--env", action="append", default=[])
    a = ap.parse_args()
    work = pathlib.Path(a.work)
    bench.remove("bench-engine-0", "bench-engine-1", "bench-smsc", "bench-postgres")
    if not a.imported:
        shutil.rmtree(work / "data", ignore_errors=True)
        (work / "data").mkdir(parents=True)
        (work / "results").mkdir(exist_ok=True)
    result = json.loads((work / "results" / "big.json").read_text()) if a.imported else {"cards": a.cards, "delay_ms": a.delay_ms}
    a.cards = result["cards"]

    def note(k, v):
        result[k] = v
        (work / "results" / "big.json").write_text(json.dumps(result, indent=1))
        series()

    def series():
        """all rows so far, with those of earlier calls"""
        head = list(dict.fromkeys(k for r in rows for k in r))
        with open(work / "results" / "big-series.csv", "w", encoding="utf-8", newline="") as f:
            w = csv.DictWriter(f, head, restval="", lineterminator="\n")
            w.writeheader()
            w.writerows(rows)

    rows = []
    if a.imported:
        with open(work / "results" / "big-series.csv", encoding="utf-8", newline="") as f:
            rows = list(csv.DictReader(f))
    bench.start_postgres(work / "data", [])
    bench.psql("CREATE EXTENSION IF NOT EXISTS pg_stat_statements")
    bench.migrate(a.bin)
    bench.start_smsc(a.bin, a.delay_ms, [])
    bench.start_engine(a.bin, 0, a.env)
    if not a.imported:
        note("import", do_import(a, rows))
        print("import", json.dumps(result["import"]), flush=True)
        bench.start_engine(a.bin, 0, a.env)  # its memory without the import
    everyone = {"profile_ids": [bench.psql("SELECT id FROM profiles")]}
    only = a.only or ["whole", "takeover", "por"]
    # A number of its own for each campaign of the database.
    first = int(bench.psql("SELECT count(*) FROM campaigns")) + 1
    if "whole" in only:
        note("whole", campaign(a, rows, "whole", first, a.cards, everyone, "none"))
    if "takeover" in only:
        for i in range(2):
            bench.start_engine(a.bin, i, a.env, True)
        bench.shared(range(2))
        note("takeover", campaign(a, rows, "takeover", first + 1, a.cards, everyone, "none", a.cards // 2))
        bench.remove("bench-engine-0", "bench-engine-1")
        bench.start_engine(a.bin, 0, a.env)
    if "por" in only:
        group = bench.psql("INSERT INTO card_groups (name) VALUES ('por-' || now()) RETURNING id")
        bench.psql(f"INSERT INTO card_group_members (card_group_id, card_id) SELECT '{group}', id FROM cards ORDER BY iccid LIMIT {a.por_cards}")
        note("por", campaign(a, rows, "por", first + 2, a.por_cards, {"card_group_id": group}, "submit"))
    note("sizes_mb", {k: round(v / 1e6) for k, v in bench.sizes().items()})
    print("sizes", result["sizes_mb"], flush=True)
    bench.remove("bench-engine-0", "bench-engine-1", "bench-smsc", "bench-postgres")


if __name__ == "__main__":
    main()
