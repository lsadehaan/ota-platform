#!/usr/bin/env python3
"""The same content for many cards, by SMS and by SCP81 (BIP), through a real SMS chain.

Runs on the engine's host (Linux, root, Docker), against a deployment that is there: the engine,
go-smsc, and a simulated network whose cards check every command. That one is not part of this project: it
answers GET /cards with what its cards did, and hands the triggers for a data channel to bipcard.
bipcard plays the cards' data channel. Python standard library only.

  export API_KEY=...
  sms.py prepare --cards 100000 --groups 100000,5000
  sms.py prepare-bip --cards 100000
  C=http://10.100.0.1:8710/cards                                     # the simulated network
  sms.py run --cards-url $C --label ten --group 100000 --commands 10                # ten SMS, ten PoRs
  sms.py run --cards-url $C --label long --group 100000 --commands 1 --fill 10      # one command in ten SMS
  sms.py run --cards-url $C --label bip --group 100000 --commands 10 --bip          # the same ten commands by BIP

A command is SELECT EF and UPDATE BINARY and fills its SMS: 98 bytes in one. Every run writes <out>/<label>.json
and prints it in short: SMS/s, cards/s, time per card, CPU per SMS, and what the cards say they ran.
"""
import argparse
import concurrent.futures
import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

KEY = os.environ.get("API_KEY", "")
KIC, KID = "404142434445464748494a4b4c4d4e4f", "505152535455565758595a5b5c5d5e5f"  # published test keys
PSK = "7e24067817fae0d743d6ce1f32539163"  # test key
SD_AID = "a000000151000000"
RFM_AID = "//aid/A000000087/1002FF49FF0589"  # RFM of ADF.USIM


def call(method, url, body=None, ctype="application/json", timeout=900, ok=()):
    data = body if body is None or isinstance(body, bytes) else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method, headers={"Authorization": "Bearer " + KEY, "Content-Type": ctype})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            raw = r.read()
    except urllib.error.HTTPError as e:
        if e.code in ok:
            return None
        sys.exit(f"{method} {url}: HTTP {e.code}: {e.read()[:500]!r}")
    return json.loads(raw) if raw[:1] in (b"{", b"[") else None


def sql(a, q):
    # the statistics of a campaign that has just ended are old: no nested loops over a guess of a few rows
    r = subprocess.run(a.psql.split() + ["-qtA", "-c", "SET enable_nestloop = off; " + q], capture_output=True, text=True)
    if r.returncode:
        sys.exit(f"psql: {r.stderr}")
    return r.stdout.strip()


def command(fill):
    """A script that fills `fill` SMS: AES blocks, 14 bytes of counter, padding counter and checksum, 10 of header."""
    room = (137 if fill == 1 else 132 * fill) - 10
    room = room // 16 * 16 - 14
    out, off = "00a4000c026f7b", 0
    room -= 7
    while room > 0:
        n = min(91, room) if room - 91 >= 6 or room <= 91 else room - 6
        out += f"00d6{off:04x}{n - 5:02x}" + "a5" * (n - 5)
        off, room = off + n - 5, room - n
    return out


def apdus(script):
    b, out = bytes.fromhex(script), []
    while b:
        n = 5 + b[4]
        out.append(b[:n])
        b = b[n:]
    return out


def expanded(cmds):
    """Command script in expanded format, indefinite length (TS 102 226 5.2.1)."""
    return "ae80" + "".join("22" + (f"{len(c):02x}" if len(c) < 128 else f"81{len(c):02x}") + c.hex() for c in cmds) + "0000"


def these(a):
    return f"iccid LIKE '{a.iccid}%' AND iccid >= '{a.iccid}{a.first:0{19 - len(a.iccid)}d}'"


def prepare(a):
    def app(name, tar, por):
        return {"name": name, "tar": tar, "kic_algo": "AES", "kic_mode": "AES_CBC", "kid_algo": "AES", "kid_mode": "AES_CMAC",
                "certification_mode": "CC", "ciphered": True, "counter_mode": "COUNTER_MUST_BE_HIGHER",
                "por_mode": "REPLY_ALWAYS" if por else "NO_REPLY", "por_protocol": "SMS_DELIVER_REPORT",
                "por_ciphered": por, "por_cert_mode": "CC" if por else "NO_SECURITY"}
    call("POST", a.api + "/api/v1/profiles", {"name": a.profile, "pid": 127, "dcs": 246, "buffer_size": 140, "max_concat_sms": 10,
                                              "applications": [app("files", "b00001", True), app("isd", "b20100", False)]})
    t = time.time()
    for first in range(a.first, a.first + a.cards, 50000):
        rows = ["iccid,imsi,msisdn,profile_name,kic,kid"]
        rows += [f"{a.iccid}{i:0{19 - len(a.iccid)}d},{a.imsi}{i:0{15 - len(a.imsi)}d},{a.msisdn}{i:07d},{a.profile},{KIC},{KID}"
                 for i in range(first, min(a.first + a.cards, first + 50000))]
        b = "bench" + str(time.time_ns())
        body = (f'--{b}\r\nContent-Disposition: form-data; name="file"; filename="cards.csv"\r\nContent-Type: text/csv\r\n\r\n'
                + "\n".join(rows) + f"\r\n--{b}--\r\n").encode()
        call("POST", a.api + "/api/v1/cards/import", body, f"multipart/form-data; boundary={b}", timeout=3600)
    print(f"{a.cards} cards in {time.time() - t:.0f} s")
    ids = sql(a, f"SELECT id FROM cards WHERE {these(a)} ORDER BY iccid").split()
    for n in map(int, a.groups.split(",")):
        g = call("POST", a.api + "/api/v1/card-groups", {"name": f"{a.profile}-{n}"})["data"]["id"]
        for i in range(0, n, 1000):
            call("POST", f"{a.api}/api/v1/card-groups/{g}/members", {"card_ids": ids[i:min(n, i + 1000)]})


def prepare_bip(a):
    """SCP81 settings and a PSK for the first cards: SGP.02 identity, from a made-up EID."""
    rows = [r.split("|") for r in sql(a, f"SELECT id, iccid FROM cards WHERE {these(a)} ORDER BY iccid LIMIT {a.cards}").split()]
    t = time.time()
    for i in range(0, len(rows), 5000):
        call("POST", a.api + "/api/v1/key-imports", {"source": "benchmark", "mode": "insert-only", "cards": [
            {"iccid": iccid, "keysets": [{"kvn": 64, "keys": [{"kid": 1, "type": "scp81_psk", "value": PSK}]}]} for _, iccid in rows[i:i + 5000]]})
    print(f"{len(rows)} PSKs in {time.time() - t:.0f} s")
    t = time.time()

    def put(row):
        card, iccid = row
        call("PUT", f"{a.api}/api/v1/cards/{card}/scp81", {"sd_aid": SD_AID, "identity_format": "sgp02",
                                                           "eid": "8999901" + iccid.zfill(25), "kvn": 64, "psk_kid": 1, "psk_source": "stored"})
    with concurrent.futures.ThreadPoolExecutor(32) as ex:
        list(ex.map(put, rows))
    print(f"{len(rows)} settings in {time.time() - t:.0f} s")


def cpu():
    """CPU seconds so far, by container, and of the whole host: {name: (since when, seconds)}. A restart starts at 0 again."""
    def docker(*args):
        return subprocess.run(["docker", *args], capture_output=True, text=True, check=True).stdout
    out = {}
    for line in docker("inspect", "--format", "{{.Id}} {{.State.StartedAt}} {{.Name}}", *docker("ps", "-q").split()).splitlines():
        cid, since, name = line.split()
        with open(f"/sys/fs/cgroup/system.slice/docker-{cid}.scope/cpu.stat", encoding="ascii") as f:
            out[name.lstrip("/")] = (since, int(f.readline().split()[1]) / 1e6)
    with open("/proc/stat", encoding="ascii") as f:
        v = [int(x) for x in f.readline().split()[1:9]]
    hz = os.sysconf("SC_CLK_TCK")
    out["host"] = ("", (sum(v) - v[3] - v[4] - v[7]) / hz)  # without idle, iowait and steal
    return out


def run(a):
    script = command(a.fill)
    group = sql(a, f"SELECT id FROM card_groups WHERE name = '{a.profile}-{a.group}'")
    if not group:
        sys.exit(f"no card group {a.profile}-{a.group}: sms.py prepare --groups")
    prof = [p for p in call("GET", a.api + "/api/v1/profiles?" + urllib.parse.urlencode({"search": a.profile, "page_size": 100}))["data"] if p["name"] == a.profile][0]
    apps = {x["name"]: x["id"] for x in prof["applications"]}
    body = {"name": f"{a.label}-{int(time.time())}", "card_group_id": group, "max_attempts": a.attempts, "start": True}
    if a.throttle:
        body["throttle_sms_per_sec"] = a.throttle
    if a.bip:
        cmds = apdus(script) * a.commands
        per = a.commands_per_script * len(apdus(script))
        steps = [{"name": f"part {i // per + 1}", "kind": "rfm", "target": RFM_AID, "script_hex": expanded(cmds[i:i + per])}
                 for i in range(0, len(cmds), per)]
        body |= {"template": {"id": "scp81_script", "params": {"steps": steps}}, "application_id": apps["isd"]}
    else:
        body["commands"] = [{"application_id": apps["files"], "script_hex": script, "expect_response": True}] * a.commands
    if a.bip_url:
        call("POST", a.bip_url + "/reset")
    cards0, cpu0, t0 = call("GET", a.cards_url), cpu(), time.time()
    cid = call("POST", a.api + "/api/v1/campaigns", body)["data"]["id"]
    timeline, most = [], 0
    while True:
        d = call("GET", f"{a.api}/api/v1/campaigns/{cid}")["data"]
        st = d["stats"]
        timeline.append([round(time.time() - t0, 1), st["completed"], st["failed"], st["unknown"], st["in_progress"]])
        most = max(most, st["in_progress"])
        if d["status"] not in ("running", "scheduled", "draft", "paused"):
            break
        if time.time() - t0 > a.timeout:
            sys.exit(f"campaign {cid} still runs after {a.timeout} s: {st}")
        time.sleep(1)
    cpu1, t1 = cpu(), time.time()
    time.sleep(8)  # the last rows are written and the last sessions closed
    cards1 = call("GET", a.cards_url)
    db = json.loads(sql(a, f"""
      WITH m AS (SELECT card_id, min(sent_at) FILTER (WHERE event = 0) AS sent FROM message_events WHERE campaign_id = '{cid}'
                   AND (event = 1 OR event = 0 AND direction = 'MT') AND sent_at >= to_timestamp({t0 - 1}) GROUP BY card_id HAVING bool_or(event = 1)),
           d AS (SELECT card_id, max(updated_at) AS done, (array_agg(status ORDER BY transition_seq DESC))[1] AS status FROM card_states
                   WHERE campaign_id = '{cid}' AND updated_at >= to_timestamp({t0 - 1}) GROUP BY card_id),
           l AS (SELECT sent, done, status, extract(epoch FROM done - sent) AS s FROM m JOIN d USING (card_id))
      SELECT json_build_object('cards', count(*), 'seconds', extract(epoch FROM max(done) - min(sent)),
        'p50_s', round((percentile_cont(0.5) WITHIN GROUP (ORDER BY s) FILTER (WHERE status = 'completed'))::numeric, 2),
        'p95_s', round((percentile_cont(0.95) WITHIN GROUP (ORDER BY s) FILTER (WHERE status = 'completed'))::numeric, 2),
        'p99_s', round((percentile_cont(0.99) WITHIN GROUP (ORDER BY s) FILTER (WHERE status = 'completed'))::numeric, 2),
        'max_s', round(max(s)::numeric, 2),
        'sms', (SELECT count(*) FROM message_events WHERE campaign_id = '{cid}' AND event = 1 AND sent_at >= to_timestamp({t0 - 1})),
        'receipts', (SELECT count(*) FROM message_events WHERE campaign_id = '{cid}' AND event = 2 AND sent_at >= to_timestamp({t0 - 1})),
        'pors', (SELECT count(*) FROM message_events WHERE campaign_id = '{cid}' AND event = 4 AND por IS NOT NULL AND sent_at >= to_timestamp({t0 - 1})))
      FROM l"""))
    errors = sql(a, f"SELECT coalesce(json_object_agg(last_error, n), '{{}}') FROM (SELECT last_error, count(*) AS n FROM card_states "
                    f"WHERE campaign_id = '{cid}' AND updated_at >= to_timestamp({t0 - 1}) AND status IN ('failed', 'unknown') GROUP BY 1) x")
    ran = {k: cards1[k] - cards0[k] for k in cards1 if k != "cards"}  # that one counts a card once since the start
    sent, secs = ran["sms"], db["seconds"]
    if not secs or not sent:
        sys.exit(f"campaign {cid} is {d['status']} and sent nothing: {st} {errors}")
    used = {k: round(v - cpu0[k][1], 1) for k, (since, v) in cpu1.items() if k in cpu0 and cpu0[k][0] == since}
    r = {"label": a.label, "args": {k: v for k, v in vars(a).items() if k not in ("do", "psql")}, "campaign_id": cid, "started": round(t0, 1), "status": d["status"], "stats": st,
         "cards_without_sms": st["total"] - db["cards"],
         "wall_s": round(t1 - t0, 1), "content_bytes": len(script) // 2 * a.commands, "db": db, "errors": json.loads(errors), "cards_ran": ran,
         "sms_per_s": round(sent / secs, 1), "cards_per_s": round(db["cards"] / secs, 1), "sms_per_card": round(sent / db["cards"], 2),
         "campaign_100k_min": round(100000 / (db["cards"] / secs) / 60, 1), "most_in_progress": most, "restarted": sorted(cpu1.keys() - used.keys()),
         "cpu_s": used, "host_cpu_ms_per_sms": round(1000 * used["host"] / sent, 2), "host_cpu_ms_per_card": round(1000 * used["host"] / db["cards"], 2),
         "cores": {k: round(v / (t1 - t0), 2) for k, v in used.items() if v / (t1 - t0) > 0.01}, "timeline": timeline}
    if a.bip_url:
        r["bip"] = call("GET", a.bip_url + "/stats")
    os.makedirs(a.out, exist_ok=True)
    with open(f"{a.out}/{a.label}.json", "w", encoding="utf-8") as f:
        json.dump(r, f, indent=1)
    print(json.dumps({k: v for k, v in r.items() if k not in ("timeline", "args", "cpu_s")}))


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("do", choices=["prepare", "prepare-bip", "run"])
    ap.add_argument("--api", default="http://127.0.0.1:8080")
    ap.add_argument("--psql", default="docker exec -i postgres psql -U ota -d ota", help="how to reach the engine's database")
    ap.add_argument("--profile", default="bench-sms")
    ap.add_argument("--cards", type=int, default=100000)
    ap.add_argument("--first", type=int, default=0, help="number of the first card, when others have the first MSISDNs")
    ap.add_argument("--groups", default="100000")
    ap.add_argument("--iccid", default="89993")
    ap.add_argument("--imsi", default="00101")
    ap.add_argument("--msisdn", default="9991")
    ap.add_argument("--cards-url", default="", help="the simulated network's GET /cards: counters, among them sms and ran")
    ap.add_argument("--bip-url", default="", help="bipcard")
    ap.add_argument("--label", default="run")
    ap.add_argument("--group", type=int, default=100000, help="cards of the campaign: the group of this size")
    ap.add_argument("--commands", type=int, default=1, help="commands per card")
    ap.add_argument("--fill", type=int, default=1, help="SMS that each command fills")
    ap.add_argument("--bip", action="store_true", help="by SCP81: the same commands in admin sessions")
    ap.add_argument("--commands-per-script", type=int, default=10)
    ap.add_argument("--throttle", type=int, default=0, help="SMS per second")
    ap.add_argument("--attempts", type=int, default=1)
    ap.add_argument("--timeout", type=int, default=5400)
    ap.add_argument("--out", default="results")
    a = ap.parse_args()
    if not KEY:
        sys.exit("API_KEY is not set")
    if a.do == "run" and not a.cards_url:
        ap.error("run needs --cards-url")
    {"prepare": prepare, "prepare-bip": prepare_bip, "run": run}[a.do](a)


if __name__ == "__main__":
    main()
