#!/usr/bin/env bash
set -euo pipefail

# Existing slots can have the old FE_PORT/API_PORT labels. Use ELIDA's
# actual control listener and never probe the proxy as a health endpoint.
exec node --input-type=module <<'NODE'
import assert from 'node:assert/strict';

const control = process.env.ELIDA_CONTROL_LISTEN;
assert.match(control, /^127\.0\.0\.1:\d+$/, 'expected a loopback control listener');
async function probe(path) {
  const response = await fetch('http://' + control + path, {
    redirect: 'error', signal: AbortSignal.timeout(5000)
  });
  assert.equal(response.status, 200, path + ' returned HTTP ' + response.status);
  return response;
}
const health = await probe(process.env.HARNESS_HEALTH_CHECK_PATH || '/control/health');
assert.equal((await health.json()).status, 'ok');
await probe('/control/ready');
console.log('ELIDA control listener healthy and ready at ' + control);
NODE
