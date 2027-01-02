// Use the release engine directly. The CLI bundles an npm publisher and
// an entire npm installation even for GitHub-only releases.
import semanticRelease, { getLogger, resolveConfig, resolveEnvCi } from "@semantic-release/core";

export function isReleasePush(env) {
  return env.GITHUB_ACTIONS === "true" &&
    env.GITHUB_EVENT_NAME === "push" &&
    env.GITHUB_REF === "refs/heads/main";
}

export async function releaseConfig() {
  const { env, stdout, stderr } = process;
  const cwd = process.cwd();
  const context = {
    cwd, env, stdout, stderr,
    logger: getLogger({ stdout, stderr }),
    envCi: resolveEnvCi({ cwd, env }),
  };
  const { options, plugins } = await resolveConfig(context, {}, { buildPlugins: true });
  return { context: { ...context, options }, plugins };
}

if (import.meta.main) {
  if (!isReleasePush(process.env)) {
    throw new Error("Release requires a GitHub Actions push to main");
  }
  await semanticRelease(await releaseConfig());
}
