import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { releaseConfig, isReleasePush } from "./release.mjs";

test("the release lockfile excludes the bundled npm CLI", () => {
  const lock = JSON.parse(readFileSync(new URL("../package-lock.json", import.meta.url), "utf8"));
  const bundled = Object.keys(lock.packages).filter(path => /(^|\/)node_modules\/npm$/.test(path));
  assert.deepEqual(bundled, []);
});

test("only GitHub Actions pushes to main can publish", () => {
  const push = { GITHUB_ACTIONS: "true", GITHUB_EVENT_NAME: "push", GITHUB_REF: "refs/heads/main" };
  assert.equal(isReleasePush(push), true);
  assert.equal(isReleasePush({}), false);
  assert.equal(isReleasePush({ ...push, GITHUB_EVENT_NAME: "pull_request" }), false);
  assert.equal(isReleasePush({ ...push, GITHUB_REF: "refs/heads/staging" }), false);
});

test("load ELIDA's GitHub release pipeline without the npm publisher", async () => {
  const { context, plugins } = await releaseConfig();
  assert.deepEqual(context.options.branches, ["main"]);
  assert.equal(context.options.tagFormat, "v${version}");
  assert.deepEqual(context.options.plugins, [
    "@semantic-release/commit-analyzer",
    "@semantic-release/release-notes-generator",
    "@semantic-release/github",
  ]);
  for (const [message, expected] of [
    ["fix(deps): patch a vulnerability", "patch"],
    ["perf(proxy): reduce latency", "patch"],
    ["feat(proxy): add a route", "minor"],
    ["build(deps): update release tooling", null],
  ]) {
    const result = await plugins.analyzeCommits({ ...context, commits: [{ message }] });
    assert.equal(result ?? null, expected);
  }
});
