//go:build !kv_diagnostics

package proxy

import (
	"net/http"
	"time"
)

// Normal builds have no lab timing state, clocks or output.
type kvLabTrace struct{}
type labPacers struct{}

func (*kvLabTrace) begin()                                   {}
func (*kvLabTrace) decided(*labPacers, *kvRoute, string)     {}
func kvLabDispatch(*http.Request) error                      { return nil }
func (*kvLabTrace) firstText(time.Time)                      {}
func (*kvLabTrace) finish(time.Time, string, string, string) {}
