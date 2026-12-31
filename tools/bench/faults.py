#!/usr/bin/env python3
"""Stops things in the middle of a campaign and asks the cards what they ran.

    faults.py --bin bin --snapshot empty --engines 2

Uses a snapshot of bench.py. Each fault gets its own campaign over all cards:

    kill      kill -9 of an engine. The others take over its cards, then a new one starts
    answer    kill -9 of an engine that has stored the answers of cards and not their next states: the engine that
              takes the cards over applies these answers, and none of these commands ends unknown
    freeze    SIGSTOP of an engine until its claim has expired and the others have its cards, then SIGCONT: it has to stop
    postgres  kill -9 of Postgres under the engines
    smsc      the SMSC drops all links and refuses new ones for 10 s
    away      the same for 90 s, longer than SMPP_SUBMIT_TIMEOUT_SEC: the cards wait and lose no attempt
    overlap   kill -9 of an engine while two campaigns over the same cards run: no card gets the second one
              before it has ended the first

With more than one engine also:

    link      one engine has no link to the SMSC for 45 s: the others take over its cards
    join      one more engine starts, and is stopped normally later
    pause     paused at one engine, 10 s later resumed at another: no SMS leaves in between
    abort     aborted at one engine: after that no SMS leaves at any
    cap       a rate cap of the link that the engines keep to together, also while one is killed and comes back

By default each card gets two commands and answers with an SMS, and 1 % of the SMS are lost or lose their receipt and
answer. The SMSC sends receipts and answers over any link, so most come to an engine that does not have the card. After
each fault: every card has ended, the totals are the card states, no command of a card has two counters, and the cards'
own record (simcard): no command ran twice or in the wrong order, a completed card ran all of them, a failed one not the
one it failed on, and no card got two campaigns mixed.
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


# Longer than the SMSC takes to send an answer again over another link.
ENV = ["ENGINE_RESPONSE_TIMEOUT_SEC=45"]


class Engines:
    def __init__(self, bindir, n):
        self.bin, self.n, self.up = bindir, n, set()
        for i in range(n):
            self.start(i)
        self.shared()

    def start(self, i):
        bench.start_engine(self.bin, i, ENV, self.n > 1)
        self.up.add(i)

    def signal(self, i, sig):
        docker("kill", "-s", sig, f"bench-engine-{i}")
        self.up.discard(i)

    def shared(self):
        """seconds until the engines that are up have all cards"""
        t = time.time()
        if self.n > 1:
            bench.shared(self.up)
        return round(time.time() - t, 1)

    def call(self, *request):
        return bench.call(min(self.up), *request)


def ports(name):
    """the local TCP ports of the container's process (host network)"""
    pid = docker("inspect", "-f", "{{.State.Pid}}", name)
    return {ln.split()[3].rsplit(":", 1)[1] for ln in bench.sh("ss", "-Htnp").split("\n") if f"pid={pid}," in ln}


def die_with_answers(engines, i, campaign):
    """Kills an engine that cannot store card states for some seconds, but messages. Returns how many cards have a stored
    answer that their state does not show; they are in the table bench_answered."""
    lock = subprocess.Popen(["docker", "exec", "bench-postgres", "psql", "-U", "ota", "-d", "ota", "-c",
                             "SET application_name = 'bench-lock'; BEGIN; LOCK TABLE card_states IN SHARE MODE; SELECT pg_sleep(60)"],
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    time.sleep(6)
    mine = ",".join(sorted(ports(f"bench-engine-{i}")))
    engines.signal(i, "KILL")
    # Postgres would still finish what the dead engine asked for once the lock is gone.
    bench.psql(f"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE client_port IN ({mine})")
    since = bench.psql(f"SELECT created_at FROM campaigns WHERE id = '{campaign}'")
    bench.psql(f"""DROP TABLE IF EXISTS bench_answered; CREATE TABLE bench_answered AS
        SELECT s.card_id, s.current_step FROM (SELECT DISTINCT ON (card_id) * FROM card_states WHERE campaign_id = '{campaign}' AND updated_at >= '{since}'
                               ORDER BY card_id, transition_seq DESC) s
        JOIN message_events m ON m.message_id = s.last_msg_id AND m.sent_at >= '{since}' AND m.event = 4
        JOIN engines e ON s.card_group = ANY(e.groups) AND e.name = 'engine-{i}'
        WHERE s.status LIKE 'awaiting%'""")
    bench.psql("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'bench-lock'")
    lock.wait()
    return int(bench.psql("SELECT count(*) FROM bench_answered"))


def received():
    return json.loads(bench.smsc("GET", "/"))["received"]


def cause(fault, engines, c, total, out):
    """makes the fault and repairs it"""
    done, last = (lambda: stats(c)["completed"]), engines.n - 1
    if fault in ("kill", "overlap"):
        engines.signal(last, "KILL")
        if engines.n > 1:
            out["others_have_the_cards_s"] = engines.shared()
        engines.start(last)
        out["shared_again_s"] = engines.shared()
    elif fault == "answer":
        out["answers_stored_and_not_applied"] = die_with_answers(engines, last, c)
        if engines.n > 1:
            out["others_have_the_cards_s"] = engines.shared()
        engines.start(last)
        out["shared_again_s"] = engines.shared()
        return out["answers_stored_and_not_applied"] > 0
    elif fault == "freeze":
        before = done()
        engines.signal(last, "STOP")
        if engines.n > 1:
            out["others_have_the_cards_s"] = engines.shared()
        else:
            engines.start(1)
        until("the other engines work", lambda: done() > before + total / 20, 120)
        docker("kill", "-s", "CONT", f"bench-engine-{last}")
        until("the frozen engine stops", lambda: not running(f"bench-engine-{last}"), 60)
        if engines.n > 1:
            engines.start(last)
            out["shared_again_s"] = engines.shared()
        else:
            engines.signal(1, "KILL")
            engines.start(0)
    elif fault == "postgres":
        docker("kill", "-s", "KILL", "bench-postgres")
        docker("start", "bench-postgres")
        until("Postgres is back", lambda: subprocess.run(["docker", "exec", "bench-postgres", "pg_isready", "-U", "ota"],
                                                         capture_output=True).returncode == 0, 300)
        time.sleep(5)
        out["engines_that_stopped"] = [i for i in engines.up if not running(f"bench-engine-{i}")]
        for i in out["engines_that_stopped"]:
            engines.start(i)
        engines.shared()
    elif fault == "smsc":
        bench.smsc("POST", "/outage?s=10")
        time.sleep(10)
    elif fault == "away":
        since = bench.psql("SELECT now()")
        bench.smsc("POST", "/outage?s=90")
        time.sleep(90)
        # An SMS that was under way when the links broke may cost an attempt, one that never left must not.
        out["attempts_lost"] = int(bench.psql(f"""SELECT count(*) FROM card_states WHERE campaign_id = '{c}' AND updated_at >= '{since}'
            AND (last_error LIKE '%refused%' OR last_error LIKE '%no link%') AND last_error NOT LIKE '%trying again in%'"""))
        out["cards_that_waited"] = int(bench.psql(f"""SELECT count(DISTINCT card_id) FROM card_states WHERE campaign_id = '{c}'
            AND updated_at >= '{since}' AND last_error LIKE '%no link%trying again in%'"""))
        return not out["attempts_lost"]
    elif fault == "link":
        bench.smsc("POST", f"/outage?s=45&system_id=ota-{last}")
        engines.up.discard(last)
        time.sleep(25)
        rows = bench.pjson("SELECT count(*) FROM engines WHERE cardinality(groups) = 0")
        if rows:
            sys.exit("the engine without a link gave its cards away too early")
        until("the others have its cards", lambda: bench.pjson("SELECT count(*) FROM engines WHERE cardinality(groups) = 0") == 1, 15)
        engines.up.add(last)
        out["shared_again_s"] = engines.shared()
    elif fault == "join":
        engines.start(engines.n)
        out["joined_s"] = engines.shared()
        until("it works", lambda: done() > total / 2, 600)
        engines.up.discard(engines.n)
        t = time.time()
        docker("stop", "-t", "60", f"bench-engine-{engines.n}")
        out["stop_s"] = round(time.time() - t, 1)
        out["others_have_the_cards_s"] = engines.shared()
    elif fault == "pause":
        engines.call("POST", f"/api/v1/campaigns/{c}/pause")
        at = received()
        time.sleep(3)
        out["sent_after_the_pause"] = (now := received()) - at
        time.sleep(7)
        out["sent_3_s_after_the_pause"] = received() - now
        bench.call(last, "POST", f"/api/v1/campaigns/{c}/resume")
        if out["sent_3_s_after_the_pause"]:
            return False
    elif fault == "abort":
        bench.call(last, "POST", f"/api/v1/campaigns/{c}/abort")
        time.sleep(1)
        at = received()
        time.sleep(10)
        out["sent_1_s_after_the_abort"] = received() - at
        return not out["sent_1_s_after_the_abort"]
    elif fault == "cap":
        cap, rates = 1000, []

        def watch(seconds):
            for _ in range(seconds // 5):
                at, t = received(), time.time()
                time.sleep(5)
                rates.append(round((received() - at) / (time.time() - t)))

        engines.call("PUT", "/api/v1/smsc/rate-cap", {"rate_cap_sms_per_sec": cap})
        time.sleep(6)  # the engines read it every 2 s, and what the workers have already goes out
        watch(20)
        engines.signal(last, "KILL")
        watch(30)
        engines.start(last)
        engines.shared()
        time.sleep(5)  # while cards change their engine the parts of the rate add up to less
        watch(20)
        engines.call("PUT", "/api/v1/smsc/rate-cap", {"rate_cap_sms_per_sec": None})
        out["cap"], out["sms_per_s"] = cap, rates
        return max(rates) <= cap * 1.05 and min(rates[:4] + rates[-3:]) >= cap * 0.9
    return True


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--bin", required=True, type=lambda p: str(pathlib.Path(p).resolve()))
    ap.add_argument("--work", default="/var/lib/ota-bench")
    ap.add_argument("--snapshot", required=True)
    ap.add_argument("--engines", type=int, default=1)
    ap.add_argument("--delay-ms", type=int, default=2000)
    ap.add_argument("--por", choices=list(bench.POR), default="submit")
    ap.add_argument("--commands", type=int, default=2)
    ap.add_argument("--smsc", action="append", default=[], help="option for simcard (default -lose=0.01)")
    ap.add_argument("--faults", help="default: all")
    a = ap.parse_args()
    faults = a.faults or "kill,answer,freeze,postgres,smsc,away,overlap" + (",link,join,pause,abort,cap" if a.engines > 1 else "")
    bench.start_postgres(bench.restore(a, a.snapshot), ["synchronous_commit=off"])
    docker("update", "--restart", "no", "bench-postgres")
    bench.migrate(a.bin)
    bench.start_smsc(a.bin, a.delay_ms, a.smsc or ["-lose=0.01"])
    bench.psql(f"UPDATE applications SET {bench.POR[a.por]}")
    engines = Engines(a.bin, a.engines)
    profile = bench.psql("SELECT id FROM profiles WHERE name = 'bench'")
    app = bench.psql(f"SELECT id FROM applications WHERE profile_id = '{profile}'")
    failed, earlier = False, []
    for number, fault in enumerate(faults.split(","), 1):
        tags = [f"{number:04x}{k:02x}" for k in range(2 if fault == "overlap" else 1)]
        started = [engines.call("POST", "/api/v1/campaigns", {
            "name": f"fault-{fault}", "profile_ids": [profile], "max_attempts": 5, "start": True,
            "commands": bench.commands(app, tag, a.commands, a.por)})["data"]["id"] for tag in tags]
        c = started[0]
        total = stats(c)["total"]
        # The cap comes at once: it needs SMS left to send until the test ends, and several engines send most within half a minute.
        if fault != "cap":
            until("a quarter of the cards", lambda: stats(c)["completed"] > total / 4, 600)
        out, t = {"completed_before": stats(c)["completed"]}, time.time()
        ok = cause(fault, engines, c, total, out)
        out["fault_s"], cards = round(time.time() - t, 1), []
        for c, tag in zip(started, tags):
            until("the campaign ends", lambda: bench.psql(f"SELECT status FROM campaigns WHERE id = '{c}'") not in ("running", "paused"), 1200)
            # The answers to an aborted campaign's last SMS are still on their way.
            time.sleep(5)
            s, r = stats(c), check(c)
            counted = {k: s[k] for k in ("completed", "failed", "unknown", "skipped") if s[k]}
            ok = (ok and sum(counted.values()) == total and counted == r["states"] and not r["commands_with_two_counters"]
                  and not r["steps_stored_twice"] and ("skipped" in counted) == (fault == "abort"))
            card, fine = bench.check_cards(c, tag, a.commands)
            cards.append(card)
            ok = ok and fine
        if fault == "answer":
            r["of_these_unknown"] = int(bench.psql(f"""SELECT count(*) FROM bench_answered a JOIN card_states s USING (card_id, current_step)
                WHERE s.campaign_id = '{c}' AND s.status = 'unknown'"""))
            ok = ok and not r["of_these_unknown"]
        if len(started) > 1:
            r["cards_with_both_at_once"] = overlaps(*started)
            ok = ok and not r["cards_with_both_at_once"]
        failed |= not ok
        earlier += zip(started, tags)
        print("ok  " if ok else "FAIL", fault, json.dumps({**out, "totals": s, **r, "simcard": cards}), flush=True)
    late = [c for c, tag in earlier if not bench.check_cards(c, tag, a.commands)[1]]
    if late:
        print("FAIL a command of an earlier campaign ran later:", late)
    print("simcard", bench.smsc("GET", "/").strip())
    for i in range(a.engines):
        log = subprocess.run(["docker", "logs", f"bench-engine-{i}"], capture_output=True, text=True).stderr.split("\n")
        bad = [ln for ln in log if '"level":"error"' in ln or '"level":"fatal"' in ln]
        if bad:
            print(f"engine {i}: {len(bad)} errors since its last start, first: {bad[0][:600]}")
    if failed or late:
        sys.exit("the containers are left as they are")
    bench.remove("bench-smsc", "bench-postgres", *[f"bench-engine-{i}" for i in range(a.engines + 1)])


if __name__ == "__main__":
    main()
