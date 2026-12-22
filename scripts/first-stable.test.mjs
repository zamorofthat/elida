import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { analyzeCommits } from "@semantic-release/commit-analyzer";

const config = fileURLToPath(new URL("../.releaserc.cjs", import.meta.url));

test("a reviewed staging merge can graduate once, then normal releases resume", async (t) => {
  const cwd = mkdtempSync(join(tmpdir(), "elida-release-"));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const git = (...args) => execFileSync("git", [
    "-c", "user.name=Test", "-c", "user.email=test@localhost",
    "-c", "commit.gpgSign=false", "-c", "core.hooksPath=/dev/null", ...args,
  ], { cwd, encoding: "utf8" }).trim();
  git("init", "-q", "-b", "main");
  git("commit", "-q", "--allow-empty", "-m", "fix(cli): baseline");
  git("switch", "-q", "-c", "staging");
  git("commit", "-q", "--allow-empty", "-m", "feat(cli): onboarding");
  const approved = git("rev-parse", "HEAD^{tree}");
  git("switch", "-q", "main");

  const analyze = async (tree, version = "0.36.0", message = "feat(cli): onboarding") => {
    const head = git("rev-parse", "HEAD");
    const context = {
      cwd, branch: { name: "main" }, lastRelease: { version }, logger: { log() {} },
      env: { ELIDA_1_0_TREE: tree, GITHUB_SHA: head },
      commits: [{ hash: head, message }],
    };
    const plugin = execFileSync(process.execPath, ["-p", "require(process.argv[1]).plugins[0]", config], {
      env: { ...process.env, ELIDA_1_0_TREE: tree }, encoding: "utf8",
    }).trim();
    if (plugin === "@semantic-release/commit-analyzer") return analyzeCommits({}, context);
    const { analyzeCommits: run } = await import("../" + plugin);
    return run({}, context);
  };

  assert.equal(await analyze(""), "minor");
  await assert.rejects(analyze(approved), /merge/);
  git("merge", "-q", "--no-ff", "staging", "-m", "Merge staging into main");
  assert.equal(await analyze(approved), "major");
  await assert.rejects(analyze("a".repeat(40)), /tree/);
  await assert.rejects(analyze(approved, "1.0.0"), /0\.x/);
  assert.equal(await analyze("", "1.0.0", "fix(cli): patch"), "patch");
  assert.equal(await analyze("", "1.0.0"), "minor");
  assert.equal(await analyze("", "1.0.0", "docs(cli): usage"), null);
});
