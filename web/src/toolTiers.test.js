import { describe, it, expect } from 'vitest'
import { toolTier } from './toolTiers'

describe('toolTier', () => {
  it("classifies Claude Code's tools", () => {
    expect(toolTier('Read')).toBe('safe')
    expect(toolTier('Edit')).toBe('modify')
    expect(toolTier('Agent')).toBe('delegate')
    expect(toolTier('Bash')).toBe('danger')
  })

  // OpenCode and Codex name their tools in lower or snake case.
  it("classifies other clients' tools whatever their case", () => {
    expect(toolTier('read')).toBe('safe')
    expect(toolTier('list')).toBe('safe')
    expect(toolTier('web_fetch')).toBe('safe')
    expect(toolTier('todowrite')).toBe('safe')
    expect(toolTier('write')).toBe('modify')
    expect(toolTier('apply_patch')).toBe('modify')
    expect(toolTier('task')).toBe('delegate')
    expect(toolTier('bash')).toBe('danger')
    expect(toolTier('shell')).toBe('danger')
    expect(toolTier('exec_command')).toBe('danger')
  })

  it('leaves tools it does not know as unknown', () => {
    expect(toolTier('mcp__github__create_issue')).toBe('unknown')
    expect(toolTier('')).toBe('unknown')
    expect(toolTier(undefined)).toBe('unknown')
  })
})
