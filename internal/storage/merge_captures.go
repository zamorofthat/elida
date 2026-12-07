package storage

import (
	"sort"
	"strings"
)

// truncatedMark ends a captured body that was cut to a size limit.
const truncatedMark = "...[truncated]"

// MergeCaptures combines a session's two sets of captures into the one list
// stored with it. all is every forwarded request (capture-all mode); flagged
// is the policy engine's captures for a flagged session. The two limit body
// sizes separately, and the engine also captures requests the proxy refused,
// which were never forwarded and so are not in all.
//
// A request present in both is kept once, with the fuller copy of each body.
// The result is ordered by time.
func MergeCaptures(all, flagged []CapturedRequest) []CapturedRequest {
	if len(all) == 0 {
		return flagged
	}
	out := append([]CapturedRequest(nil), all...)
	used := make([]bool, len(all))
	for _, f := range flagged {
		matched := false
		for i := range all {
			if used[i] || all[i].Method != f.Method || all[i].Path != f.Path || !sameBody(all[i].RequestBody, f.RequestBody) {
				continue
			}
			used[i], matched = true, true
			out[i].RequestBody = fuller(out[i].RequestBody, f.RequestBody)
			out[i].ResponseBody = fuller(out[i].ResponseBody, f.ResponseBody)
			if out[i].StatusCode == 0 {
				out[i].StatusCode = f.StatusCode
			}
			break
		}
		if !matched {
			out = append(out, f)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Timestamp.Before(out[j].Timestamp) })
	return out
}

// sameBody reports whether two captured bodies are copies of one body, each
// possibly cut to a different limit.
func sameBody(a, b string) bool {
	ta, cutA := strings.CutSuffix(a, truncatedMark)
	tb, cutB := strings.CutSuffix(b, truncatedMark)
	switch {
	case !cutA && !cutB:
		return a == b
	case cutA && cutB:
		return strings.HasPrefix(ta, tb) || strings.HasPrefix(tb, ta)
	case cutA:
		return strings.HasPrefix(b, ta)
	default:
		return strings.HasPrefix(a, tb)
	}
}

// fuller picks the more complete of two copies of one body: a whole one over
// a cut one, otherwise the longer.
func fuller(a, b string) string {
	cutA, cutB := strings.HasSuffix(a, truncatedMark), strings.HasSuffix(b, truncatedMark)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	case cutA != cutB:
		if cutA {
			return b
		}
		return a
	case len(b) > len(a):
		return b
	}
	return a
}
