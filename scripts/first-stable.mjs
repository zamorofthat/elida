// Only loaded for the explicitly approved first stable release. Keep the
// default semantic-release rules for every other push, including after 1.0.
import { execFileSync } from "node:child_process";

export function analyzeCommits(_, { cwd, env, branch, lastRelease }) {
  const git = (...args) => execFileSync("git", args, { cwd, encoding: "utf8" }).trim();
  if (!/^0\.\d+\.\d+$/.test(lastRelease?.version)) {
    throw new Error("First stable release requires a previous 0.x release. Clear ELIDA_1_0_TREE.");
  }
  const [head, ...parents] = git("rev-list", "--parents", "-n", "1", "HEAD").split(" ");
  if (branch.name !== "main" || head !== env.GITHUB_SHA || parents.length !== 2) {
    throw new Error("First stable release requires the checked-out promotion merge on main.");
  }
  const tree = git("rev-parse", "HEAD^{tree}");
  if (tree !== env.ELIDA_1_0_TREE || tree !== git("rev-parse", "HEAD^2^{tree}")) {
    throw new Error("Promotion and staging must both match the approved Git tree.");
  }
  return "major";
}
