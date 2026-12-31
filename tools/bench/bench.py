#!/usr/bin/env python3
"""Campaign benchmark of the engine and its database on one Linux host with Docker.

    bench.py prepare --bin bin --snapshot empty --cards 200000
    bench.py prepare --bin bin --snapshot full --cards 200000 --history 62
    bench.py run --bin bin --snapshot full --label baseline --runs 2
    bench.py migrate --bin bin-new --snapshot full --to full-new

--bin is a directory with ota-engine, db-migrate and simcard (tools/bench/build.sh). A snapshot is a copy of
Postgres' data directory with the cards and the old campaigns in it; every run starts from a fresh copy. Results go to
<work>/results/<label>.json, a summary to stdout. See README.md. Python standard library only.
"""
import argparse
import json
import os
import pathlib
import re
import shutil
import statistics
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request

PG_IMAGE = "timescale/timescaledb:2.32.2-pg16"
RUN_IMAGE = "debian:bookworm-slim"
DSN = "postgres://ota:ota@127.0.0.1:5432/ota?sslmode=disable"
KEY = "bench-only-admin-key-000000000000"
MASTER = "00112233445566778899aabbccddeeff" * 2  # a benchmark's throwaway key
HERE = pathlib.Path(__file__).resolve().parent
POR = {"none": "por_mode = 'NO_REPLY', por_ciphered = false, por_cert_mode = 'NO_SECURITY'",
       "report": "por_mode = 'REPLY_ALWAYS', por_protocol = 'SMS_DELIVER_REPORT', por_ciphered = true, por_cert_mode = 'CC'",
       "submit": "por_mode = 'REPLY_ALWAYS', por_protocol = 'SMS_SUBMIT', por_ciphered = true, por_cert_mode = 'CC'"}
FINAL = "('completed', 'failed', 'unknown')"


def sh(*cmd, **kw):
    r = subprocess.run([str(c) for c in cmd], capture_output=True, text=True, **kw)
    if r.returncode:
        sys.exit(f"{' '.join(map(str, cmd))[:300]}: exit {r.returncode}\n{r.stdout[-2000:]}\n{r.stderr[-4000:]}")
    return r.stdout.strip()


def psql(sql, *extra):
    return sh("docker", "exec", "-i", "bench-postgres", "psql", "-U", "ota", "-d", "ota", "-qAtX", "-v", "ON_ERROR_STOP=1",
              *extra, input=sql)


def pjson(sql):
    out = psql(sql)
    return json.loads(out) if out else None


def remove(*names):
    for n in names:
        subprocess.run(["docker", "rm", "-f", "-v", n], capture_output=True)


def start_postgres(data, settings):
    remove("bench-postgres")
    cmd = ["docker", "run", "-d", "--name", "bench-postgres", "--network", "host", "--shm-size", "4g",
           "-e", "POSTGRES_USER=ota", "-e", "POSTGRES_PASSWORD=ota", "-e", "POSTGRES_DB=ota",
           "-v", f"{data}:/var/lib/postgresql/data", PG_IMAGE, "postgres",
           "-c", "shared_preload_libraries=timescaledb,pg_stat_statements", "-c", "listen_addresses=127.0.0.1",
           "-c", "pg_stat_statements.track=all", "-c", "max_wal_size=4GB", "-c", "max_connections=300", "-c", "wal_compression=on"]
    for s in settings:
        cmd += ["-c", s]
    sh(*cmd)
    for _ in range(300):
        r = subprocess.run(["docker", "exec", "bench-postgres", "psql", "-h", "127.0.0.1", "-U", "ota", "-d", "ota", "-c", "SELECT 1"],
                           capture_output=True, env=dict(os.environ, PGPASSWORD="ota"))
        if r.returncode == 0:
            return
        time.sleep(1)
    sys.exit("Postgres did not start")


def stop_postgres():
    sh("docker", "stop", "-t", "300", "bench-postgres")
    remove("bench-postgres")


def migrate(bindir):
    t = time.time()
    sh("docker", "run", "--rm", "--network", "host", "-v", f"{bindir}:/b:ro", "-e", f"DATABASE_URL={DSN}",
       "-e", f"OTA_KEYSTORE_MASTER_KEY={MASTER}", RUN_IMAGE, "/b/db-migrate")
    return round(time.time() - t, 1)


def start_smsc(bindir, delay_ms, extra):
    remove("bench-smsc")
    sh("docker", "run", "-d", "--name", "bench-smsc", "--network", "host", "-v", f"{bindir}:/b:ro", RUN_IMAGE, "/b/simcard",
       f"-delay={delay_ms}ms", *extra)


def smsc(method, path):
    with urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:8090" + path, method=method), timeout=60) as r:
        return r.read().decode()


def commands(app, tag, n, por):
    """n commands: SELECT EF 6F7B, UPDATE BINARY of 12 bytes. The last 4 bytes, tag (6 digits) and step, are what the card
    notes when it runs one."""
    return [{"application_id": app, "script_hex": f"00a4000c026f7b00d600000cffffffffffffffff{tag}{i:02x}", "expect_response": por != "none"}
            for i in range(1, n + 1)]


def check_cards(campaign, tag, n):
    """Compares what the cards ran with what the engine says, once no SMS is on its way to a card any more. Every number
    except ran_all has to be 0."""
    while json.loads(smsc("GET", "/"))["on_the_way"]:
        time.sleep(0.2)
    want = [f"{tag}{i:02x}" for i in range(1, n + 1)]
    since = psql(f"SELECT created_at FROM campaigns WHERE id = '{campaign}'")
    engine = {}
    for ln in psql(f"""SELECT DISTINCT ON (s.card_id) c.msisdn, s.status, s.current_step FROM card_states s JOIN cards c ON c.id = s.card_id
            WHERE s.campaign_id = '{campaign}' AND s.updated_at >= '{since}' ORDER BY s.card_id, s.transition_seq DESC""").split("\n"):
        number, status, step = ln.split("|")
        engine[number.lstrip("+")] = (status, int(step))
    out = dict.fromkeys(("ran_all", "ran_twice", "out_of_order", "mixed_with_another_campaign", "completed_but_not_run", "failed_but_run",
                         "went_on_without_a_step", "not_one_command"), 0)
    ran = {}
    for ln in smsc("GET", "/ran").split("\n"):
        number, _, ids = ln.partition(" ")
        ids = ids.split()
        out["not_one_command"] += any(x[0] == "?" for x in ids)
        mine = [i for i, x in enumerate(ids) if x.startswith(tag)]
        if mine:
            ran[number.lstrip("+")] = [ids[i] for i in mine]
            out["mixed_with_another_campaign"] += mine[-1] - mine[0] + 1 != len(mine)
    for number, (status, step) in engine.items():
        got = ran.pop(number, [])
        out["ran_all"] += got == want
        out["ran_twice"] += len(set(got)) != len(got)
        out["out_of_order"] += got != want[:len(got)] and len(set(got)) == len(got)
        out["completed_but_not_run"] += status == "completed" and set(got) != set(want)
        out["failed_but_run"] += status == "failed" and f"{tag}{step:02x}" in got
        out["went_on_without_a_step"] += not set(want[:step - 1]) <= set(got)
    out["not_in_the_campaign"] = len(ran)
    out["unreadable"] = json.loads(smsc("GET", "/"))["unreadable"]
    return out, not any(v for k, v in out.items() if k != "ran_all")


def start_engine(bindir, i, env, several=False):
    name = f"bench-engine-{i}"
    remove(name)
    cmd = ["docker", "run", "-d", "--name", name, "--network", "host", "-v", f"{bindir}:/b:ro"]
    base = {"DATABASE_URL": DSN, "OTA_API_ADDR": f"127.0.0.1:{8080 + i}", "OTA_KEYSTORE_MASTER_KEY": MASTER, "API_KEY": KEY,
            "SMPP_HOST": "127.0.0.1", "SMPP_PORT": "2775", "SMPP_SYSTEM_ID": f"ota-{i}", "SMPP_PASSWORD": "ota",
            "SMPP_SOURCE_ADDR": "357", "GOMEMLIMIT": "4GiB", "OTA_INSTANCE": f"engine-{i}"}
    if several:
        base |= {"OTA_CLUSTER_URL": f"http://127.0.0.1:{9080 + i}", "OTA_CLUSTER_ADDR": f"127.0.0.1:{9080 + i}", "OTA_CLUSTER_KEY": MASTER}
    base.update(e.split("=", 1) for e in env)
    for k, v in base.items():
        cmd += ["-e", f"{k}={v}"]
    sh(*cmd, RUN_IMAGE, "/b/ota-engine")
    for _ in range(120):
        try:
            call(i, "GET", "/api/v1/profiles?page_size=1")
            return
        except OSError:
            time.sleep(0.5)
    sys.exit(f"engine {i} did not start:\n" + subprocess.run(["docker", "logs", "--tail", "40", name], capture_output=True, text=True).stderr)


def shared(engines):
    """waits until these engines have all card groups, in equal parts"""
    want = sorted(f"engine-{i}" for i in engines)
    for _ in range(240):
        rows = pjson("SELECT json_agg(json_build_array(name, cardinality(groups)) ORDER BY name) FROM engines WHERE expires_at > now()") or []
        if [r[0] for r in rows] == want and sum(r[1] for r in rows) == 256 and max(r[1] for r in rows) - min(r[1] for r in rows) < len(want):
            return
        time.sleep(0.25)
    sys.exit(f"the engines do not share the cards: {rows}")


def call(i, method, path, body=None, ctype="application/json", timeout=600):
    data = body if body is None or isinstance(body, bytes) else json.dumps(body).encode()
    req = urllib.request.Request(f"http://127.0.0.1:{8080 + i}{path}", data=data, method=method)
    req.add_header("Authorization", "Bearer " + KEY)
    if data is not None:
        req.add_header("Content-Type", ctype)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            raw = r.read()
            return json.loads(raw) if raw[:1] in (b"{", b"[") else raw
    except urllib.error.HTTPError as e:
        sys.exit(f"{method} {path}: HTTP {e.code}: {e.read()[:500]!r}")


def import_cards(count):
    prof = call(0, "POST", "/api/v1/profiles", {
        "name": "bench", "pid": 127, "dcs": 246, "buffer_size": 140, "max_concat_sms": 1,
        "applications": [{
            "name": "bench", "tar": "b00001", "kic_algo": "AES", "kic_mode": "AES_CBC", "kic_keyset_id": 1,
            "kid_algo": "AES", "kid_mode": "AES_CMAC", "kid_keyset_id": 1, "certification_mode": "CC",
            "ciphered": True, "counter_mode": "COUNTER_MUST_BE_HIGHER", "por_mode": "NO_REPLY",
            "por_protocol": "SMS_DELIVER_REPORT", "por_ciphered": False, "por_cert_mode": "NO_SECURITY"}]})["data"]
    for first in range(0, count, 50000):
        rows = ["iccid,imsi,msisdn,profile_name,kic,kid"]
        # Test keys, the same for every card.
        rows += [f"89990{i:014d},00101{i:010d},3160{i:08d},bench,404142434445464748494a4b4c4d4e4f,505152535455565758595a5b5c5d5e5f"
                 for i in range(first, min(first + 50000, count))]
        b = "bench-boundary"
        body = (f"--{b}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"cards.csv\"\r\nContent-Type: text/csv\r\n\r\n"
                + "\n".join(rows) + f"\r\n--{b}--\r\n").encode()
        call(0, "POST", "/api/v1/cards/import", body, f"multipart/form-data; boundary={b}", timeout=3600)
    n = int(psql("SELECT count(*) FROM cards"))
    if n != count:
        sys.exit(f"{n} cards imported, want {count}")
    return prof["id"]


def load_history(campaigns, days):
    """campaigns old campaigns, spread over the last days, four at a time."""
    sql = (HERE / "history.sql").read_text()
    todo, lock, failed = list(range(campaigns)), threading.Lock(), []

    def worker():
        while not failed:
            with lock:
                if not todo:
                    return
                n = todo.pop(0)
            try:
                psql(sql, "-v", f"n={n}", "-v", f"age={2 + (days - 2) * (campaigns - 1 - n) / max(campaigns - 1, 1):.0f}")
            except SystemExit as e:
                failed.append(str(e))
            print(f"history {n + 1}/{campaigns}", file=sys.stderr, flush=True)

    ts = [threading.Thread(target=worker) for _ in range(4)]
    [t.start() for t in ts]
    [t.join() for t in ts]
    if failed:
        sys.exit(failed[0])


def settle():
    """Do now what the database would do in the background during the runs."""
    for job in psql("SELECT job_id FROM timescaledb_information.jobs WHERE proc_name IN ('policy_compression', 'policy_columnstore')").split():
        psql(f"CALL run_job({job})")
    psql("VACUUM ANALYZE")


def cpu_seconds(name):
    cid = sh("docker", "inspect", "-f", "{{.Id}}", name)
    text = pathlib.Path(f"/sys/fs/cgroup/system.slice/docker-{cid}.scope/cpu.stat").read_text()
    return int(re.search(r"usage_usec (\d+)", text).group(1)) / 1e6


def host_cpu():
    v = [int(x) for x in pathlib.Path("/proc/stat").read_text().split("\n")[0].split()[1:9]]
    return (sum(v) - v[3] - v[4]) / os.sysconf("SC_CLK_TCK")


def sizes():
    return pjson("""SELECT json_object_agg(n, b) FROM (
        SELECT relname AS n, CASE WHEN h.hypertable_name IS NULL THEN pg_total_relation_size(c.oid) ELSE hypertable_size(c.oid) END AS b
        FROM pg_class c LEFT JOIN timescaledb_information.hypertables h ON h.hypertable_name = c.relname
        WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r') t WHERE b > 10000000""")


def measure(campaign):
    """cards/s (first SMS to last final state) and seconds per card, from the stored states."""
    since = psql(f"SELECT created_at FROM campaigns WHERE id = '{campaign}'")
    return pjson(f"""
        WITH s AS (SELECT card_id, min(updated_at) FILTER (WHERE status = 'awaiting_dlr') AS sent,
                          max(updated_at) FILTER (WHERE status IN {FINAL}) AS done
                   FROM card_states WHERE campaign_id = '{campaign}' AND updated_at >= '{since}'
                   GROUP BY card_id),
             l AS (SELECT sent, done, extract(epoch FROM done - sent) AS s FROM s)
        SELECT json_build_object('cards', count(*), 'done', count(done),
            'seconds', round(extract(epoch FROM max(done) - min(sent))::numeric, 1),
            'cards_per_s', round((count(done) / extract(epoch FROM max(done) - min(sent)))::numeric, 0),
            'p50_s', round((percentile_cont(0.5) WITHIN GROUP (ORDER BY s))::numeric, 3),
            'p99_s', round((percentile_cont(0.99) WITHIN GROUP (ORDER BY s))::numeric, 3)) FROM l""")


def campaign(profile, run, a):
    engines = a.engines
    names = ["bench-postgres", "bench-smsc"] + [f"bench-engine-{i}" for i in range(engines)]
    app = psql(f"SELECT id FROM applications WHERE profile_id = '{profile}'")
    psql("CHECKPOINT")
    psql("SELECT pg_stat_statements_reset()")
    wal = psql("SELECT pg_current_wal_lsn()")
    cpu, host, start = {n: cpu_seconds(n) for n in names}, host_cpu(), time.time()
    c = call(0, "POST", "/api/v1/campaigns", {
        "name": f"bench-{int(start)}-{run}", "profile_ids": [profile], "max_attempts": 1, "start": True,
        "commands": commands(app, f"{run:06x}", a.commands, a.por)})["data"]
    started, poll, status = time.time(), [], "running"
    while status == "running":
        if time.time() - start > a.timeout:
            sys.exit(f"campaign not finished after {a.timeout} s: {d['stats']}")
        time.sleep(1)
        t = time.time()
        d = call(run % engines, "GET", f"/api/v1/campaigns/{c['id']}")["data"]
        poll.append((time.time() - t) * 1000)
        status = d["status"]
    end = time.time()
    used = {n.removeprefix("bench-"): cpu_seconds(n) - cpu[n] for n in names}
    host = host_cpu() - host
    out = {"run": run, "status": status, "stats": d["stats"], "start_s": round(started - start, 1), "wall_s": round(end - start, 1)}
    top = pjson("""SELECT json_agg(t) FROM (SELECT left(regexp_replace(query, '\\s+', ' ', 'g'), 140) AS query, calls,
        round(total_exec_time::numeric) AS total_ms, round(mean_exec_time::numeric, 3) AS mean_ms, rows
        FROM pg_stat_statements WHERE toplevel ORDER BY total_exec_time DESC LIMIT 15) t""")
    out["wal_mb"] = float(psql(f"SELECT round(pg_wal_lsn_diff(pg_current_wal_lsn(), '{wal}') / 1e6)"))
    time.sleep(5)  # the writers' last flush
    out.update(measure(c["id"]))
    out["simcard"], ok = check_cards(c["id"], f"{run:06x}", a.commands)
    if not ok:
        sys.exit(f"the cards did not do what the engine says: {out}")
    out["cores"] = {n: round(v / (end - start), 2) for n, v in used.items()}
    out["host_cores"] = round(host / (end - start), 2)
    out["ms_per_card"] = {n: round(v * 1000 / out["cards"], 3) for n, v in used.items()}
    out["progress_ms"] = {"p50": round(statistics.median(poll), 1), "max": round(max(poll), 1)}
    out["top_statements"] = top
    return out


def snap(a, name):
    return pathlib.Path(a.work) / "snapshots" / name


def restore(a, name):
    data = pathlib.Path(a.work) / "data"
    remove("bench-postgres")
    shutil.rmtree(data, ignore_errors=True)
    if not snap(a, name).is_dir():
        sys.exit(f"no snapshot {name}")
    sh("cp", "-a", snap(a, name), data)
    return data


def save(a, name):
    stop_postgres()
    dst = snap(a, name)
    dst.parent.mkdir(parents=True, exist_ok=True)
    shutil.rmtree(dst, ignore_errors=True)
    shutil.move(pathlib.Path(a.work) / "data", dst)


def do_prepare(a):
    data = pathlib.Path(a.work) / "data"
    remove("bench-postgres")
    shutil.rmtree(data, ignore_errors=True)
    data.mkdir(parents=True)
    start_postgres(data, a.pg)
    psql("CREATE EXTENSION IF NOT EXISTS pg_stat_statements")
    migrate(a.bin)
    start_smsc(a.bin, 50, [])
    start_engine(a.bin, 0, [])
    import_cards(a.cards)
    remove("bench-engine-0", "bench-smsc")
    if a.history:
        load_history(a.history, a.days)
    settle()
    print(json.dumps({"snapshot": a.snapshot, "sizes": sizes()}))
    save(a, a.snapshot)


def do_migrate(a):
    start_postgres(restore(a, a.snapshot), a.pg)
    took = migrate(a.bin)
    settle()
    print(json.dumps({"snapshot": a.to, "migrate_s": took, "sizes": sizes()}))
    save(a, a.to)


def do_run(a):
    start_postgres(restore(a, a.snapshot), a.pg)
    took = migrate(a.bin)
    start_smsc(a.bin, a.delay_ms, a.smsc)
    psql(f"UPDATE applications SET {POR[a.por]}")
    for i in range(a.engines):
        start_engine(a.bin, i, a.env, a.engines > 1)
    if a.engines > 1:
        shared(range(a.engines))
    profile = psql("SELECT id FROM profiles WHERE name = 'bench'")
    result = {"label": a.label, "snapshot": a.snapshot, "engines": a.engines, "delay_ms": a.delay_ms, "por": a.por,
              "commands": a.commands, "smsc": a.smsc, "pg": a.pg, "env": a.env,
              "host": {"cpus": os.cpu_count(), "arch": os.uname().machine}, "migrate_s": took, "sizes_before": sizes(), "runs": []}
    for run in range(1, a.runs + 1):
        r = campaign(profile, run, a)
        result["runs"].append(r)
        print(a.label, json.dumps({k: v for k, v in r.items() if k != "top_statements"}), flush=True)
    result["sizes_after"] = sizes()
    out = pathlib.Path(a.work) / "results" / f"{a.label}.json"
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(json.dumps(result, indent=1))
    logs = "\n".join(subprocess.run(["docker", "logs", f"bench-engine-{i}"], capture_output=True, text=True).stderr
                     for i in range(a.engines))
    bad = [ln for ln in logs.split("\n") if '"level":"error"' in ln or '"level":"fatal"' in ln]
    if bad:
        print(f"{len(bad)} errors in the engine's log, first: {bad[0][:500]}")
    print("simcard", smsc("GET", "/").strip())
    if not a.keep:
        remove("bench-smsc", "bench-postgres", *[f"bench-engine-{i}" for i in range(a.engines)])


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("action", choices=["prepare", "migrate", "run"])
    ap.add_argument("--bin", required=True, type=lambda p: str(pathlib.Path(p).resolve()))
    ap.add_argument("--work", default="/var/lib/ota-bench")
    ap.add_argument("--snapshot", required=True)
    ap.add_argument("--to", help="migrate: name of the new snapshot")
    ap.add_argument("--cards", type=int, default=200000)
    ap.add_argument("--history", type=int, default=0, help="prepare: old campaigns over all cards, four rows per card each")
    ap.add_argument("--days", type=int, default=90, help="prepare: how far back the old campaigns go")
    ap.add_argument("--label", default="run")
    ap.add_argument("--runs", type=int, default=2)
    ap.add_argument("--engines", type=int, default=1)
    ap.add_argument("--delay-ms", type=int, default=50, help="time from submit to receipt")
    ap.add_argument("--por", choices=list(POR), default="none", help="answer of the card: in the delivery report or in an SMS")
    ap.add_argument("--commands", type=int, default=1, help="commands per card, one after the other")
    ap.add_argument("--timeout", type=int, default=3600)
    ap.add_argument("--pg", action="append", default=[], help="Postgres setting, name=value")
    ap.add_argument("--env", action="append", default=[], help="engine setting, NAME=value")
    ap.add_argument("--smsc", action="append", default=[], help="option for simcard, e.g. --smsc=-lose=0.01")
    ap.add_argument("--keep", action="store_true", help="leave the containers running")
    a = ap.parse_args()
    if a.action == "migrate" and not a.to:
        ap.error("migrate needs --to")
    {"prepare": do_prepare, "migrate": do_migrate, "run": do_run}[a.action](a)


if __name__ == "__main__":
    main()
