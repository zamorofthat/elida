package approval

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReviewBoundOnce(t *testing.T) {
	q := New(Config{Enabled: true})
	req := Request{Action: "inference", Subject: "client:billing", SessionID: "billing:1", Model: "m"}
	attempt := func(r Request, body, key, id string) bool {
		h := httptest.NewRequest("POST", "/v1/messages", nil)
		h.Header.Set(Header, id)
		w := httptest.NewRecorder()
		ok := q.Require(w, h, r, []byte(body), key)
		if !ok && (w.Code != 403 || strings.Contains(w.Body.String(), "private")) {
			t.Errorf("invalid rejection %d %s", w.Code, w.Body.String())
		}
		return ok
	}
	if attempt(req, "private", "first", "") {
		t.Fatal("initial grant")
	}
	list := q.List()
	if len(list) != 1 {
		t.Fatal(list)
	}
	data, _ := json.Marshal(list)
	if strings.Contains(string(data), "private") {
		t.Fatal("body stored")
	}
	id := list[0].ID
	if attempt(req, "private", "first", id) || q.ReviewAs(id, "", req.Subject, true) || !q.ReviewAs(id, "", "oidc:pat", true) || q.ReviewAs(id, "", "oidc:amy", false) {
		t.Fatal("invalid transition")
	}
	changed := req
	changed.Subject = "client:other"
	if attempt(changed, "private", "first", id) || attempt(req, "other", "first", id) || attempt(req, "private", "second", id) {
		t.Fatal("changed request granted")
	}
	var wg sync.WaitGroup
	var allowed atomic.Int32
	for range 16 {
		wg.Go(func() {
			if attempt(req, "private", "first", id) {
				allowed.Add(1)
			}
		})
	}
	wg.Wait()
	if allowed.Load() != 1 {
		t.Fatalf("granted %d", allowed.Load())
	}
}

func TestDenyExpiryAndCapacity(t *testing.T) {
	q := New(Config{Enabled: true, TTL: time.Minute})
	now := time.Now()
	q.now = func() time.Time { return now }
	q.limit = 1
	req := Request{Action: "settings.write", Subject: "oidc:requester"}
	attempt := func(id string) int {
		r := httptest.NewRequest("PUT", "/control/settings", nil)
		r.Header.Set(Header, id)
		w := httptest.NewRecorder()
		if q.Require(w, r, req, nil, "") {
			t.Fatal("granted")
		}
		return w.Code
	}
	attempt("")
	id := q.List()[0].ID
	if !q.ReviewAs(id, "", "oidc:other", false) || attempt(id) != 403 || attempt("") != 429 {
		t.Fatal("deny or capacity failed")
	}
	now = now.Add(time.Minute)
	if len(q.List()) != 0 || attempt("") != 403 {
		t.Fatal("expired record not cleared")
	}
	id = q.List()[0].ID
	if !q.ReviewAs(id, "", "oidc:other", true) {
		t.Fatal("review")
	}
	now = now.Add(time.Minute)
	if attempt(id) != 403 || q.ReviewAs(id, "", "oidc:other", true) {
		t.Fatal("expired approval accepted")
	}
}
