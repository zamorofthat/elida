//go:build !kv_diagnostics

package proxy

import (
	"net/http"
	"time"
)

// Normal builds have no lab timing state, clocks or output.
type kvLabTrace struct{}

func (*kvLabTrace) begin()                                   {}
func (*kvLabTrace) decided()                                 {}
func kvLabDispatch(*http.Request)                            {}
func (*kvLabTrace) firstText(time.Time)                      {}
func (*kvLabTrace) finish(time.Time, string, string, string) {}
