"""Validate an archived matched GPU diagnostic and emit one private reporter payload."""
import argparse
import hashlib
import json
import math
from pathlib import Path
import re

import compare_revisions as c


REVIEW = {"experiment_id", "problem_id", "baseline_revision", "candidate_revision",
          "change", "hypothesis", "expected_effect", "selection_criteria", "decision",
          "reason", "evidence_sha256"}
FIELDS = ("round", "build", "profile", "requests", "switches", "uncached_tokens",
          "p50_ms", "p95_ms", "rps", "late")


def sha(data):
    return hashlib.sha256(data).hexdigest()


def inventory(root, expected):
    index = root/"SHA256SUMS"
    if index.is_symlink():
        raise ValueError("unexpected inventory link")
    raw = index.read_bytes()
    if sha(raw) != expected:
        raise ValueError("review does not match checksum inventory")
    hashes = {}
    for line in raw.decode().splitlines():
        digest, sep, name = line.partition("  ./")
        if (not sep or not re.fullmatch("[0-9a-f]{64}", digest) or name in hashes
                or any(part in ("", ".", "..") for part in name.split("/"))):
            raise ValueError("invalid inventory")
        hashes[name] = digest

    def read(path):
        # Never follow a path supplied by a report or the checksum list.
        key = path.relative_to(root).as_posix()
        if path.parent.is_symlink() or path.is_symlink() or key not in hashes:
            raise ValueError("missing or linked evidence file")
        data = path.read_bytes()
        if sha(data) != hashes[key]:
            raise ValueError("archive checksum mismatch")
        return json.loads(data), hashes[key]

    return read


def verified_trial(folder, read, spec, row, manifest):
    name = "{driver}-{round}-{build}-{profile}.json".format(**spec)
    if (any(row[k] != v for k, v in spec.items()) or row["trace"] != name or
            row["binary_sha256"] != manifest["builds"][spec["build"]]["sha256"] or
            row["workload_sha256"] != manifest["workload_sha256"]):
        raise ValueError("unexpected trial or build")
    c.check_coverage(row)
    trace, digest = read(folder/name)
    if row["trace_sha256"] != digest:
        raise ValueError("trial trace mismatch")
    requests = trace["requests"]
    counts = {(r["session"], r["turn"]): r["prompt_tokens"] for r in requests}
    if len(requests) != 640 or len(counts) != 640:
        raise ValueError("missing or duplicate request identities")
    summary = c.lab.kv.summarize(requests)
    summary["switches"] = c.trace_stats(trace)["switches"]
    summary["late"] = None
    if spec["rate"]:
        timing = c.d.timing(requests, 5, independent=spec["driver"] == "aiperf")
        summary.update({k: timing[k] for k in ("late", "clock_origin")})
    # Legacy archives lack elapsed time. Throughput comes from the
    # checksum-bound comparison report rather than the request traces.
    if (any(summary[k] != row[k] for k in summary if k not in ("token_hit_ratio", "affinity_accuracy")) or
            not math.isfinite(row["rps"]) or row["rps"] <= 0 or
            any(type(row[k]) not in (int, float) for k in ("p50_ms", "p95_ms", "rps"))):
        raise ValueError("trace does not support reported metrics")
    return {k: row[k] for k in FIELDS}, counts


def import_report(root, review):
    if (set(review) != REVIEW or not all(isinstance(v, str) for v in review.values())
            or review["decision"] not in ("held", "rejected", "inconclusive")):
        raise ValueError("expected a reviewed diagnostic decision")
    for field in ("change", "hypothesis", "expected_effect", "selection_criteria", "reason"):
        if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9 ._+,%()/=-]{0,239}", review[field]):
            raise ValueError("invalid review annotation")
    for field in ("problem_id", "experiment_id"):
        if not re.fullmatch(r"[A-Za-z0-9._:-]{1,64}", review[field]):
            raise ValueError("invalid review ID")
    for field in ("baseline_revision", "candidate_revision"):
        if not re.fullmatch("[0-9a-f]{40}", review[field]):
            raise ValueError("expected a full git revision")
    root = Path(root).resolve(strict=True)
    read = inventory(root, review["evidence_sha256"])
    manifest, _ = read(root/"manifest.json")
    if (manifest["kind"] != "gpu" or review["baseline_revision"] == review["candidate_revision"]
            or not re.fullmatch("[0-9a-f]{64}", manifest["workload_sha256"])
            or manifest["builds"]["A"]["revision"] != review["baseline_revision"]
            or manifest["builds"]["B"]["revision"] != review["candidate_revision"]):
        raise ValueError("reviewed revisions do not match evidence")
    stages = {}
    for folder in root.iterdir():
        if folder.is_symlink() or not folder.is_dir() or not (folder/"comparison.json").exists():
            continue
        data, _ = read(folder/"comparison.json")
        if data["stage"] in stages:
            raise ValueError("duplicate stage")
        stages[data["stage"]] = folder, data
    if set(stages) != {"primary", "preflight", "fixed"}:
        raise ValueError("expected three matched stages")
    host = stages["primary"][1]["host"]
    rate = stages["fixed"][1]["rate"]
    c.require_preflight(stages["preflight"][1], rate, host, manifest)
    groups = []
    for stage in ("primary", "preflight", "fixed"):
        folder, data = stages[stage]
        order = c.matrix(stage, None if stage == "primary" else rate)
        if (data["host"] != host or data["manifest"] != manifest or data["kind"] != "gpu"
                or data["tolerance_ms"] != 5 or data["order"] != order or data["rate"] != order[0]["rate"]
                or len(data["trials"]) != len(order)):
            raise ValueError("unmatched stage inputs")
        trials = []
        prompts = None
        for spec, row in zip(order, data["trials"]):
            trial, counts = verified_trial(folder, read, spec, row, manifest)
            if prompts is not None and prompts != counts:
                raise ValueError("per-turn prompt counts changed")
            prompts = counts
            trials.append(trial)
        comparison = c.compare(data["trials"])
        complete = all(g["status"] == "complete" for g in comparison.values())
        if (comparison != data["comparison"] or
                data["status"] != ("complete" if complete else "schedule missed")):
            raise ValueError("inconsistent stage verdict")
        for driver, result in comparison.items():
            selected = [t for t, spec in zip(trials, order) if spec["driver"] == driver]
            groups.append(dict(stage=stage, driver=driver, valid_rounds=result["valid"],
                               late=None if stage == "primary" else sum(t["late"] for t in selected),
                               trials=selected))
    payload = dict(review, source="kv_replay", workload_sha256=manifest["workload_sha256"])
    payload["kv"] = dict(evidence_sha256=payload.pop("evidence_sha256"), rate=rate, groups=groups)
    return payload


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("evidence", type=Path)
    parser.add_argument("review", type=Path)
    args = parser.parse_args()
    try:
        report = import_report(args.evidence, json.loads(args.review.read_bytes()))
        print(json.dumps(report, allow_nan=False, separators=(",", ":")))
    except (OSError, KeyError, TypeError, ValueError, IndexError, ArithmeticError) as exc:
        parser.error(f"cannot verify archive or review ({type(exc).__name__})")
