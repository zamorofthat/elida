package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSoakRejectsInvalidStats(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusUnauthorized, `{"error":"unauthorized"}`},
		{http.StatusOK, `{}`},
		{http.StatusOK, `{"active":-1,"heap_live_bytes":25,"goroutines":3}`},
		{http.StatusOK, `{"active":0}`},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status); _, _ = fmt.Fprint(w, tc.body) }))
		err := new(report).sampleControl(s.Client(), s.URL)
		s.Close()
		if err == nil {
			t.Errorf("accepted stats %d %s", tc.status, tc.body)
		}
	}
}

func TestSoakRecordsIdleAndLiveHeap(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"active":0,"heap_live_bytes":25,"goroutines":3}`)
	}))
	defer s.Close()
	var r report
	if err := r.sampleControl(s.Client(), s.URL); err != nil {
		t.Fatal(err)
	}
	if r.ActiveSess != 0 || r.HeapLiveBytes != 25 || r.Goroutines != 3 {
		t.Fatalf("wrong sample: %+v", r)
	}
}
