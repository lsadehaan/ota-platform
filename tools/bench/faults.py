#!/usr/bin/env python3
"""Stops things in the middle of a campaign and asks the cards what they ran.

    faults.py --bin bin --snapshot empty

Uses a snapshot of bench.py. Each fault gets its own campaign over all cards:

    kill      kill -9 of the engine, then a new one
    freeze    SIGSTOP of the engine until its claim has expired and a second one works, then SIGCONT: it has to stop
    postgres  kill -9 of Postgres under the engine
    smsc      the SMSC drops all links and refuses new ones for 10 s
    overlap   kill -9 of the engine while two campaigns over the same cards run: no card gets the second one
              before it has ended the first

By default each card gets two commands and answers with an SMS, and 1 % of the SMS are lost or lose their receipt and
answer. After each fault: every card has ended, the totals are the card states, no command of a card has two counters,
and the cards' own record (simcard): no command ran twice or in the wrong order, a completed card ran all of them, a
failed one not the one it failed on, and no card got two campaigns mixed.
"""
import argparse
import json
import pathlib
import subprocess
import sys
import time

import bench


def docker(*cmd):
    return bench.sh("docker", *cmd)


def running(name):
    return docker("inspect", "-f", "{{.State.Running}}", name) == "true"


def until(what, cond, timeout):
    end = time.time() + timeout
    while not cond():
        if time.time() > end:
            sys.exit(f"{what}: not after {timeout} s")
        time.sleep(0.5)


def stats(campaign):
    return bench.pjson(f"SELECT row_to_json(s) FROM campaign_stats s WHERE campaign_id = '{campaign}'")


def check(campaign):
    since = bench.psql(f"SELECT created_at FROM campaigns WHERE id = '{campaign}'")
    return bench.pjson(f"""
        WITH latest AS (SELECT DISTINCT ON (card_id) card_id, status FROM card_states WHERE campaign_id = '{campaign}' AND updated_at >= '{since}'
                        ORDER BY card_id, transition_seq DESC),
             states AS (SELECT status, count(*) AS n FROM latest GROUP BY status),
             twice AS (SELECT card_id FROM card_states WHERE campaign_id = '{campaign}' AND updated_at >= '{since}' AND counter <> 0
                       GROUP BY card_id, current_step HAVING count(DISTINCT counter) > 1),
             doubled AS (SELECT card_id FROM card_states WHERE campaign_id = '{campaign}' AND updated_at >= '{since}'
                         GROUP BY card_id, transition_seq HAVING count(*) > 1)
        SELECT json_build_object('states', (SELECT json_object_agg(status, n) FROM states),
            'commands_with_two_counters', (SELECT count(*) FROM twice), 'steps_stored_twice', (SELECT count(*) FROM doubled),
            'commands_sent_again', (SELECT count(*) FROM (SELECT card_id FROM card_states WHERE campaign_id = '{campaign}' AND updated_at >= '{since}'
                AND status = 'awaiting_dlr' GROUP BY card_id, current_step HAVING count(*) > 1) r))""")


def overlaps(first, second):
    """cards that got the second campaign before they had ended the first"""
    since = bench.psql(f"SELECT created_at FROM campaigns WHERE id = '{first}'")
    return int(bench.psql(f"""
        WITH a AS (SELECT card_id, max(updated_at) AS ended FROM card_states
                   WHERE campaign_id = '{first}' AND updated_at >= '{since}' GROUP BY card_id),
             b AS (SELECT card_id, min(updated_at) AS sent FROM card_states
                   WHERE campaign_id = '{second}' AND updated_at >= '{since}' AND status = 'awaiting_dlr' GROUP BY card_id)
        SELECT count(*) FROM a JOIN b USING (card_id) WHERE b.sent < a.ended"""))


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--bin", required=True, type=lambda p: str(pathlib.Path(p).resolve()))
    ap.add_argument("--work", default="/var/lib/ota-bench")
    ap.add_argument("--snapshot", required=True)
    ap.add_argument("--delay-ms", type=int, default=2000)
    ap.add_argument("--por", choices=list(bench.POR), default="submit")
    ap.add_argument("--commands", type=int, default=2)
    ap.add_argument("--smsc", action="append", default=[], help="option for simcard (default -lose=0.01)")
    ap.add_argument("--faults", default="kill,freeze,postgres,smsc,overlap")
    a = ap.parse_args()
    env = ["ENGINE_RESPONSE_TIMEOUT_SEC=15"]
    bench.start_postgres(bench.restore(a, a.snapshot), ["synchronous_commit=off"])
    docker("update", "--restart", "no", "bench-postgres")
    bench.migrate(a.bin)
    bench.start_smsc(a.bin, a.delay_ms, a.smsc or ["-lose=0.01"])
    bench.psql(f"UPDATE applications SET {bench.POR[a.por]}")
    bench.start_engine(a.bin, 0, env)
    engine = 0
    profile = bench.psql("SELECT id FROM profiles WHERE name = 'bench'")
    app = bench.psql(f"SELECT id FROM applications WHERE profile_id = '{profile}'")
    failed = False
    for number, fault in enumerate(a.faults.split(","), 1):
        tags = [f"{number:04x}{k:02x}" for k in range(2 if fault == "overlap" else 1)]
        started = [bench.call(engine, "POST", "/api/v1/campaigns", {
            "name": f"fault-{fault}", "profile_ids": [profile], "max_attempts": 5, "start": True,
            "commands": bench.commands(app, tag, a.commands, a.por)})["data"]["id"] for tag in tags]
        c = started[0]
        total = stats(c)["total"]
        until("a quarter of the cards", lambda: stats(c)["completed"] > total / 4, 600)
        before, t, name = stats(c), time.time(), f"bench-engine-{engine}"
        if fault in ("kill", "overlap"):
            docker("kill", "-s", "KILL", name)
            bench.start_engine(a.bin, engine, env)
        elif fault == "freeze":
            docker("kill", "-s", "STOP", name)
            engine = 1 - engine
            bench.start_engine(a.bin, engine, env)
            until("the second engine works", lambda: stats(c)["completed"] > before["completed"] + total / 20, 120)
            docker("kill", "-s", "CONT", name)
            until("the frozen engine stops", lambda: not running(name), 60)
        elif fault == "postgres":
            docker("kill", "-s", "KILL", "bench-postgres")
            docker("start", "bench-postgres")
            until("Postgres is back", lambda: subprocess.run(["docker", "exec", "bench-postgres", "pg_isready", "-U", "ota"],
                                                             capture_output=True).returncode == 0, 300)
            if not running(name):
                bench.start_engine(a.bin, engine, env)
        elif fault == "smsc":
            bench.smsc("POST", "/outage?s=10")
            time.sleep(10)
        back = round(time.time() - t, 1)
        ok, cards = True, []
        for c, tag in zip(started, tags):
            until("the campaign ends", lambda: bench.psql(f"SELECT status FROM campaigns WHERE id = '{c}'") != "running", 1200)
            s, r = stats(c), check(c)
            counted = {k: s[k] for k in ("completed", "failed", "unknown") if s[k]}
            ok = (ok and sum(counted.values()) == total and counted == r["states"] and not r["commands_with_two_counters"]
                  and not r["steps_stored_twice"])
            card, fine = bench.check_cards(c, tag, a.commands)
            cards.append(card)
            ok = ok and fine
        if len(started) > 1:
            r["cards_with_both_at_once"] = overlaps(*started)
            ok = ok and not r["cards_with_both_at_once"]
        failed |= not ok
        print("ok  " if ok else "FAIL", fault, json.dumps({"fault_s": back, "completed_before": before["completed"], "totals": s, **r, "simcard": cards}), flush=True)
    print("simcard", bench.smsc("GET", "/").strip())
    if failed:
        sys.exit("the containers are left as they are")
    bench.remove("bench-smsc", "bench-postgres", "bench-engine-0", "bench-engine-1")


if __name__ == "__main__":
    main()
