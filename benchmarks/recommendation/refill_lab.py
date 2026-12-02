"""Measure a real low-watermark refill through the public Feed API on target-wsl.

Usage: python3 refill_lab.py LAB_DIR --output result.json
LAB_DIR holds benchmarks/lab/run.py and bin/dreamreel from the build under test.
"""
import argparse
import base64
import concurrent.futures
import contextlib
import datetime
import hashlib
import http.client
import json
import math
import os
from pathlib import Path
import secrets
import socket
import statistics
import sys
import tempfile
import time

import yaml


def free_ports(count):
    with contextlib.ExitStack() as stack:
        socks = [stack.enter_context(socket.socket()) for _ in range(count)]
        for sock in socks:
            sock.bind(("127.0.0.1", 0))
        return [sock.getsockname()[1] for sock in socks]


def metrics(port):
    with contextlib.closing(http.client.HTTPConnection("127.0.0.1", port, timeout=5)) as conn:
        conn.request("GET", "/metrics")
        reply = conn.getresponse()
        assert reply.status == 200
        return {s.rsplit(" ", 1)[0]: float(s.rsplit(" ", 1)[1])
                for s in reply.read().decode().splitlines() if s.startswith("dreamreel_")}


def run(root):
    sys.path.insert(0, str(root))
    from run import Lab

    db_port, redis_port, direct, cached = free_ports(4)
    class LocalLab(Lab):
        def start(self, name, *args, **kwargs):
            args = list(args)
            if name == "mysqld":
                args.remove("--skip-networking")
                args.extend(["--bind-address=127.0.0.1", f"--port={db_port}"])
            if name == "redis":
                args[args.index("--port") + 1] = str(redis_port)
                args.extend(["--bind", "127.0.0.1"])
            super().start(name, *args, **kwargs)

    binary = root / "bin/dreamreel"
    result = {"date": datetime.datetime.now(datetime.timezone.utc).isoformat(),
              "binary_sha256": hashlib.sha256(binary.read_bytes()).hexdigest(), "samples": {}}
    with tempfile.TemporaryDirectory(prefix="dreamreel-refill-") as tmp, contextlib.ExitStack() as stack:
        work = Path(tmp)
        lab = LocalLab(work, work, stack)
        os.environ.setdefault("LAB_CONFIG", str(Path.home() / "DreamReel/.runtime/config.yaml"))
        lab.services()
        jwt = secrets.token_hex(32)
        internal = secrets.token_hex(32)
        def start_api(name, port, enable):
            cfg = {"host": "127.0.0.1", "port": port, "mode": "release", "jwt": {"secret": jwt, "access_ttl": "1h"},
                   "internal": {"token": internal}, "database": {"host": "127.0.0.1", "port": db_port, "user": "root", "name": "bench"},
                   "redis": {"addr": f"127.0.0.1:{redis_port}"}, "rabbitmq": {"url": os.environ["LAB_AMQP"]},
                   "recommendation": {"require_shared_sessions": True, "vector_cache": {"enabled": enable, "l1_max_entries": 10000}},
                   "log": {"level": "warn", "filename": str(work / (name + ".jsonlog"))}}
            config = work / (name + ".yaml")
            config.write_text(yaml.safe_dump(cfg))
            def ready():
                try:
                    return metrics(port).get("dreamreel_vector_subscription_ready") == int(enable)
                except OSError:
                    return False
            lab.start(name, str(binary), "-config", str(config), ready=ready, env=dict(os.environ, GOMAXPROCS="4"))
        start_api("direct", direct, False)
        start_api("cached", cached, True)
        lab.seed()
        with contextlib.closing(http.client.HTTPConnection("127.0.0.1", direct, timeout=10)) as conn:
            login = {"account": "refillviewer", "password": secrets.token_hex(12)}
            def post(path, obj, status):
                conn.request("POST", path, json.dumps(obj), {"Content-Type": "application/json"})
                resp = conn.getresponse()
                assert resp.status == status, (path, resp.status)
                return json.loads(resp.read())
            viewer = int(post("/api/users", dict(login, nickname="refillviewer"), 201)["id"])
            access = post("/api/sessions", login, 200)["access_token"]
        lab.sql(f"""INSERT INTO user_interest_profile(user_id,model,dimension,embedding_json,sample_count,last_event_id,created_at,updated_at)
                    SELECT {viewer},'hash-ngram-v1',128,vec,1,0,NOW(),NOW() FROM vectors WHERE topic=1;""")
        assert lab.sql("SELECT COUNT(*) FROM video_embedding") == "10000"

        def sql_count():
            return int(lab.sql("""SELECT COUNT(*) FROM mysql.general_log WHERE command_type IN ('Query','Execute')
                    AND LOWER(REPLACE(CONVERT(argument USING utf8mb4),CHAR(96),'')) LIKE 'select ve.video_id,%embedding_json%';"""))
        observed = {"direct": [], "cached": []}
        def session(port, check=False):
            label = "direct" if port == direct else "cached"
            elapsed = []
            seen = set()
            cursor = ""
            with contextlib.closing(http.client.HTTPConnection("127.0.0.1", port, timeout=10)) as conn:
                for page in range(1,19):
                    if check and page == 18:
                        token = json.loads(base64.urlsafe_b64decode(cursor + "==="))
                        assert token["offset"] == 170
                        key = "rec:session:{" + token["session_id"] + "}:items"
                        assert lab.redis("LLEN", key) == "200"
                        before = sql_count()
                    body = json.dumps({"scene":"recommend","limit":10,"cursor":cursor})
                    headers = {"Content-Type":"application/json", "Authorization":"Bearer " + access}
                    start = time.perf_counter_ns()
                    conn.request("POST", "/api/feed-queries", body, headers)
                    resp = conn.getresponse()
                    raw = resp.read()
                    elapsed.append((time.perf_counter_ns()-start)/1e6)
                    assert resp.status == 200, (page, resp.status)
                    reply = json.loads(raw)
                    ids = {x["video_id"] for x in reply["items"]}
                    assert len(reply["items"]) == len(ids) == 10 and not seen.intersection(ids)
                    assert reply["has_more"] and reply["next_cursor"]
                    seen.update(ids)
                    cursor = reply["next_cursor"]
                    if check and page == 18:
                        assert lab.redis("LLEN", key) == "400"
                        observed[label].append(sql_count() - before)
            return elapsed

        for port in (direct, cached, cached, direct):
            session(port)
        l1 = 'dreamreel_vector_cache_lookups_total{level="l1",result="hit"}'
        db = "dreamreel_vector_db_batch_size_count"
        for rd in range(4):
            for port in ((direct,cached) if rd % 2 == 0 else (cached,direct)):
                label = "direct" if port == direct else "cached"
                before = metrics(port)
                with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
                    timings = list(pool.map(lambda _: session(port), range(32)))
                after = metrics(port)
                hit_count = after.get(l1,0) - before.get(l1,0)
                db_calls = after[db] - before[db]
                refills = after["dreamreel_recommendation_refill_seconds_count"] - before["dreamreel_recommendation_refill_seconds_count"]
                assert refills == 32*2, refills
                if port == cached:
                    assert hit_count == 400*32 and db_calls == 0, (hit_count,db_calls)
                result["samples"].setdefault(label, []).append({"session_page_ms":timings,"refills":refills,
                    "l1_hits":hit_count,"lease_holder_db_batches":db_calls})
                print("Round", rd+1, label, "passed", flush=True)
        lab.sql("SET GLOBAL log_output='TABLE'; SET GLOBAL general_log='ON';")
        for _ in range(5):
            session(direct, True)
            session(cached, True)
        lab.sql("SET GLOBAL general_log='OFF';")
        assert observed == {"direct":[1]*5,"cached":[0]*5}, observed
        result["p18_vector_selects"] = observed
        result["fixture"] = {"videos":10000, "topics":64, "dims":128, "viewers":1,
                            "sessions_per_arm_per_round":32,"clients":4,"pages":18,"size":10}
    return result


def summarize(result):
    for name, rounds in result["samples"].items():
        for idx in (0,1,17):
            p95s = []
            for rd in rounds:
                samples = sorted(s[idx] for s in rd["session_page_ms"])
                p95s.append(samples[math.ceil(.95*len(samples))-1])
            print(name, "page", idx+1, "round p95", [round(v,3) for v in p95s], "median", round(statistics.median(p95s),3))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("lab_dir", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    opts = parser.parse_args()
    os.umask(0o077)
    data = run(opts.lab_dir.resolve())
    with opts.output.open("x") as file:
        json.dump(data, file, separators=(",", ":"))
    summarize(data)
