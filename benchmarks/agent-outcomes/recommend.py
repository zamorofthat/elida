"""Export scoped measurements or suggest a revision from an offline export."""
import argparse
import http.client
import json
import math
import os
from pathlib import Path
import re
import sys
from urllib.parse import urlencode

from run import reporter


def checked(value, pattern):
    if not isinstance(value, str) or not re.fullmatch(pattern, value):
        raise ValueError("invalid label")
    return value


def identity(value):
    return checked(value, r"[A-Za-z0-9._:-]{1,64}")


def revision(value):
    return checked(value, r"[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,127}")


def measurement(value):
    if value is not None and (type(value) not in (float, int) or not math.isfinite(value)):
        raise ValueError("invalid metric")
    return value


def citation(e):
    return dict(experiment_id=identity(e["experiment_id"]),
                recorded_at=checked(e["recorded_at"], r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z"))


def summary(e):
    # Never pass the whole record to an optimizer. Even a well-formed
    # annotation can contain untrusted instructions or private information.
    row = dict(**citation(e), source=checked(e["source"], "outcomes|comparison|kv_replay"),
               decision=checked(e["decision"], "accepted|held|inconclusive|rejected"),
               workload_sha256=checked(e["workload_sha256"], "[a-f0-9]{64}"),
               baseline_revision=revision(e["baseline_revision"]),
               candidate_revision=revision(e["candidate_revision"]))
    if row["source"] == "comparison":
        report = e["comparison_report"]
        row["evaluator_version"] = revision(e["comparison"]["evaluator_version"])
        row["status"] = checked(report["status"], "[a-z_]{1,32}")
        for k in ("matched", "unknown", "wins", "losses", "p95_duration_change_ms",
                  "cost_per_success_change_usd_micros"):
            row[k] = measurement(report[k])
    elif row["source"] == "outcomes":
        row["outcomes"] = [checked(e[k]["status"], "passed|failed|inconclusive")
                           for k in ("baseline_outcome", "candidate_outcome")]
    else:
        row["groups"] = []
        for group in e["kv"]["groups"]:
            switches = [sum(measurement(t["switches"]) for t in group["trials"]
                            if t["build"] == build and t["profile"] == "prefix") for build in "AB"]
            row["groups"].append(dict(stage=checked(group["stage"], "primary|fixed|preflight"),
                                      driver=checked(group["driver"], "native|aiperf"),
                                      valid_rounds=measurement(group["valid_rounds"]),
                                      late=measurement(group["late"]), prefix_switches=switches))
    return row


def export(api, problem):
    query = dict(problem_id=identity(problem), limit=50)
    rows, seen = [], set()
    while True:
        page = api("/control/experiments?"+urlencode(query))
        for item in page["experiments"]:
            if item["problem_id"] != problem or item["experiment_id"] in seen:
                raise ValueError("unexpected history scope or order")
            seen.add(item["experiment_id"])
            rows.append(summary(item))
        if not page.get("next_before"):
            return dict(problem_id=problem, experiments=rows)
        if not page["experiments"] or rows[-1]["experiment_id"] != page["next_before"]:
            raise ValueError("invalid history cursor")
        query["before"] = rows[-1]["experiment_id"]


def suggest(history, rollback, candidate, objective, proposal_id):
    """Only the newest record for this revision pair can support a suggestion."""
    if rollback == candidate:
        raise ValueError("identical revisions")
    for row in history["experiments"]:
        if (row["baseline_revision"], row["candidate_revision"]) != (rollback, candidate):
            continue
        if (row["source"] != "comparison" or row["decision"] != "accepted" or
                row["status"] != "ready_for_review" or row["losses"] or row["unknown"]):
            return None
        metric = {"success": "wins", "latency": "p95_duration_change_ms",
                  "cost": "cost_per_success_change_usd_micros"}[objective]
        delta = measurement(row[metric])
        if delta is None or not (delta > 0 if objective == "success" else delta < 0):
            return None
        return dict(proposal_id=identity(proposal_id), problem_id=identity(history["problem_id"]),
                    optimizer="paired-v1", objective=objective, evidence=citation(row),
                    candidate_revision=revision(candidate), rollback_revision=revision(rollback))
    return None


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="mode", required=True)
    read = commands.add_parser("export")
    read.add_argument("problem")
    read.add_argument("--port", type=int, default=9421)
    propose = commands.add_parser("suggest")
    propose.add_argument("history", type=Path)
    propose.add_argument("--rollback", required=True)
    propose.add_argument("--candidate", required=True)
    propose.add_argument("--objective", choices=("success", "cost", "latency"), required=True)
    propose.add_argument("--id", required=True)
    args = parser.parse_args()
    try:
        if args.mode == "export":
            key = os.environ.get("ELIDA_CI_REPORTER_KEY")
            if not key or not 1 <= args.port <= 65535:
                parser.error("set ELIDA_CI_REPORTER_KEY and a valid loopback port")
            data = export(reporter(args.port, key), args.problem)
        else:
            data = suggest(json.loads(args.history.read_bytes()), args.rollback, args.candidate,
                           args.objective, args.id)
        print(json.dumps(data, indent=2, allow_nan=False))
        return int(data is None)
    except (OSError, ValueError, TypeError, KeyError, OverflowError, http.client.HTTPException) as exc:
        print(f"Cannot process evidence ({type(exc).__name__})", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
