"""Build two pinned ELIDA revisions from clean exports for compare_revisions."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import subprocess
import tempfile

import lab

REVISIONS = {"A": "142ec39c40ab1d340ba7b6f17684f4da2ee35304",
             "B": "170153773195ff6cf5f19df13476406779d76330"}
IMAGE = "vllm/vllm-openai@sha256:626d4b152473e627bf5e90e91e4e37a654e9e3701c27926e89acec55a6cc3c56"
MODEL = "Qwen/Qwen2.5-7B-Instruct"
SNAPSHOT = "a09a35458c702b33eeacc393d103063234e8bc28"
WORKLOAD = "a86c9c2a2f3c5129be00924ff90bf5f5cb1e530c649a311777b554e578a3580e"
TAGS = "kv_events,kv_diagnostics"


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def marker(label):
    return "kv-lab-" + label + "-" + REVISIONS[label]


AIPERF_VERSION = "0.15.0"
ADAPTER = lab.HERE / "aiperf-adapter" / "elida_replay"
ADAPTER_FILES = ("__init__.py", "loader.py", "plugins.yaml")


def check_adapter(ap, version):
    try:
        actual, folder = subprocess.check_output(
            [ap / "venv/bin/python", "-I", "-B", ADAPTER.parent / "probe.py"],
            text=True, stderr=subprocess.PIPE).splitlines()
    except subprocess.CalledProcessError as exc:
        raise ValueError("rebuild the AIPerf environment with uv sync --locked") from exc
    if actual != version or any(sha(Path(folder)/f) != sha(ADAPTER/f) for f in ADAPTER_FILES):
        raise ValueError("reinstall the pinned AIPerf adapter")


def inputs(smoke):
    files = [lab.HERE / name for name in ("lab.py", "diagnostics.py", "compare_revisions.py",
             "pair_build.py", "aiperf_replay.py", "docker-compose.yml", "fixture.go",
             "aiperf-adapter/pyproject.toml", "aiperf-adapter/uv.lock",
             "aiperf-adapter/probe.py", "../../scripts/kv_bench.py")]
    files.extend(ADAPTER/f for f in ADAPTER_FILES)
    files.extend(sorted((lab.HERE / "configs").glob("*.yaml")))
    harness = hashlib.sha256("".join(map(sha, files)).encode()).hexdigest()
    if hashlib.sha256(json.dumps(lab.agents(32, 20), sort_keys=True).encode()).hexdigest() != WORKLOAD:
        raise ValueError("unexpected workload")
    return dict(kind="smoke" if smoke else "gpu", harness_sha256=harness, workload_sha256=WORKLOAD,
                model=MODEL, snapshot=SNAPSHOT, image=IMAGE, go="go1.27.5", cgo=0, tags=TAGS,
                aiperf=AIPERF_VERSION, native=platform.python_version())


def check_binaries(folder, builds):
    if set(builds) != set(REVISIONS):
        raise ValueError("expected two builds")
    for label, rev in REVISIONS.items():
        item = builds[label]
        path = folder / label / "elida"
        if (item["revision"] != rev or item["path"] != label+"/elida" or not path.is_file()
                or item["sha256"] != sha(path) or marker(label).encode() not in path.read_bytes()):
            raise ValueError(f"unexpected build {label}")


def create(folder, smoke):
    manifest = inputs(smoke)
    env = dict(os.environ, CGO_ENABLED="0", GOWORK="off", GOFLAGS="")
    if not smoke:
        env.update(GOOS="linux", GOARCH="amd64")
    info = json.loads(subprocess.check_output(["go", "env", "-json", "GOOS", "GOARCH", "GOVERSION"], env=env))
    if info["GOVERSION"] != manifest["go"]:
        raise ValueError("Go 1.27.5 required")
    manifest.update(target=info["GOOS"]+"/"+info["GOARCH"], builds={})
    folder.mkdir(mode=0o700, parents=True)
    root = lab.HERE.parents[1]
    for label, rev in REVISIONS.items():
        dest = folder / label / "elida"
        dest.parent.mkdir()
        with tempfile.TemporaryDirectory() as tmp:
            archive = Path(tmp) / "src.tar"
            subprocess.run(["git", "archive", "--output", archive, rev], cwd=root, check=True)
            subprocess.run(["tar", "-xf", archive], cwd=tmp, check=True)
            subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", "-tags", TAGS,
                            "-ldflags", "-X main.Version="+marker(label), "-o", dest, "./cmd/elida"],
                           cwd=tmp, env=env, check=True)
        manifest["builds"][label] = dict(revision=rev, sha256=sha(dest), path=label+"/elida")
    check_binaries(folder, manifest["builds"])
    if smoke:
        subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", "-tags", "kv_events",
                        "-o", folder/"fixture", "fixture.go"], cwd=lab.HERE, env=env, check=True)
        manifest["fixture_sha256"] = sha(folder/"fixture")
    (folder/"manifest.json").write_text(json.dumps(manifest, indent=2))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    kind = parser.add_mutually_exclusive_group(required=True)
    kind.add_argument("--smoke", action="store_true")
    kind.add_argument("--gpu", action="store_true")
    parser.add_argument("directory", type=Path)
    args = parser.parse_args()
    create(args.directory.resolve(), args.smoke)
