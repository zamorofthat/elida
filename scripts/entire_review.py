"""Read-only pre-merge check for ELIDA PRs. Requires authenticated gh and entire CLIs."""
import argparse
import json
import subprocess
import sys

REPO = "zamorofthat/elida"
REVIEWERS = ("Code review", "Slop")


def read_json(*args):
    return json.loads(subprocess.check_output(args, timeout=45))


def reviewer_runs(change_id, sha):
    # Entire lists project runs newest first. A pending retry supersedes a success.
    latest = {}
    args = ["entire", "project", "agent", "run", "list", "--project",
            "gh/" + REPO.split("/")[0], "--limit", "100", "--json"]
    cursor = None
    while True:
        page = read_json(*args, *(["--cursor", cursor] if cursor else []))
        for run in page["items"]:
            if run["change_id"] == change_id and run["head_sha"] == sha:
                latest.setdefault(run["agent"]["name"], (run["id"], run["status"]))
        cursor = page.get("next_cursor")
        if not cursor or all(name in latest for name in REVIEWERS):
            return {name: latest.get(name, (None, "missing")) for name in REVIEWERS}


def check(number):
    query = ("gh", "pr", "view", str(number), "--repo", REPO, "--json",
             "headRefName,baseRefName,headRefOid,isCrossRepository")
    pr = read_json(*query)
    if pr["isCrossRepository"]:
        raise ValueError("cannot verify a fork using the upstream branch's trail")
    branch, sha = pr["headRefName"], pr["headRefOid"]
    scope = ("--repo", "gh/" + REPO, "--branch", branch, "--json")
    trail = read_json("entire", "trail", "show", *scope)
    current = [c for c in trail["changes"] if c.get("current")]
    if len(current) != 1:
        raise ValueError("no unique Entire change for this branch")
    change = current[0]
    reviewed_head = (change.get("mergeability") or {}).get("head_sha")
    if (change["branch"] != branch or change["base"] != pr["baseRefName"]
            or not sha or reviewed_head != sha):
        raise ValueError("Entire has not matched the PR base and head yet")

    runs = reviewer_runs(change["id"], sha)
    report = read_json("entire", "trail", "finding", "list", *scope,
                       "--status", "open", "--freshness", "current")
    if report["trail"]["id"] != trail["id"]:
        raise ValueError("Entire changed trails during review")
    print(f"PR #{number} at {sha}  {report['trail']['url']}")
    for name, (_, status) in runs.items():
        print(f"{name}: {status}")
    for finding in report["findings"]:
        location = finding.get("location") or {}
        path = location.get("filePath", "trail")
        line = location.get("startLine")
        if line:
            path = f"{path}:{line}"
        print(f"[{finding['severity']}] {path} {finding['body']}")
    if report["has_more"] is not False:
        raise ValueError("see the trail for additional findings")
    if report["findings"] or report["counts"]["Open"] != 0:
        raise ValueError("review all open findings, including Low, then recheck")
    if any(not run_id or status != "succeeded" for run_id, status in runs.values()):
        raise ValueError("both Entire reviewers must succeed on this commit")
    # A retry can replace the findings without changing the PR head.
    if reviewer_runs(change["id"], sha) != runs:
        raise ValueError("Entire review runs changed while reading findings, recheck the PR")
    if read_json(*query) != pr:
        raise ValueError("PR changed during review, recheck the new head")
    print("Entire passed with no open findings.")


def main(number):
    try:
        check(number)
    except (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError) as exc:
        print(f"Entire review on hold: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("pr", type=int)
    sys.exit(main(parser.parse_args().pr))
