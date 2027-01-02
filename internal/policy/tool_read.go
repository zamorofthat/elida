package policy

import "path/filepath"

// WithAgentToolPolicy pins the current risk ladder, tool rules and revision
// through reservation. Check without recording the proposal a second time.
// A zero epoch refuses the operation, just as it does for audited terms.
func (e *Engine) WithAgentToolPolicy(chain []string, name, arguments string, visit func(uint64, uint64) error) error {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, id := range chain {
		if e.blockedByRiskLocked(id) {
			return visit(0, e.agentRevision)
		}
	}
	for _, rule := range e.compiledToolRules {
		if rule.Action != "block" && rule.Action != "terminate" {
			continue
		}
		switch rule.Type {
		case RuleTypeToolBlocked:
			for _, pattern := range rule.GlobPatterns {
				if match, err := filepath.Match(pattern, name); err != nil || match {
					return visit(0, e.agentRevision)
				}
			}
		case RuleTypeToolArgumentPattern:
			for _, re := range rule.CompiledPatterns {
				if re.MatchString(arguments) {
					return visit(0, e.agentRevision)
				}
			}
		}
	}
	return visit(e.enforcementEpochLocked(), e.agentRevision)
}
