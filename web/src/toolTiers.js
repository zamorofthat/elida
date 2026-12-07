// Risk tiers for tool calls. Clients name the same tools differently
// (Claude Code "Read", OpenCode "read", Codex "apply_patch"), so names are
// compared with case and separators removed.
const TIERS = {
  safe: ['read', 'view', 'glob', 'grep', 'list', 'ls', 'webfetch', 'websearch', 'todoread', 'todowrite', 'updateplan'],
  modify: ['edit', 'write', 'multiedit', 'notebookedit', 'patch', 'applypatch'],
  delegate: ['agent', 'task', 'taskcreate', 'teamcreate', 'skill'],
  danger: ['bash', 'execute', 'shell', 'exec', 'execcommand'],
}

const BY_NAME = Object.fromEntries(
  Object.entries(TIERS).flatMap(([tier, names]) => names.map((n) => [n, tier])),
)

// toolTier returns 'safe', 'modify', 'delegate', 'danger' or 'unknown'.
export function toolTier(name) {
  const key = String(name ?? '').toLowerCase().replace(/[^a-z0-9]/g, '')
  return BY_NAME[key] || 'unknown'
}
