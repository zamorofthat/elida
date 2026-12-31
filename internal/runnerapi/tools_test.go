package runnerapi

import (
	"crypto/rand"
	"encoding/json/v2"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"elida/internal/approval"
	"elida/internal/policy"
	"elida/internal/session"
	"elida/internal/toolauth"
)

func TestPrivateToolRoutes(t *testing.T) {
	m := session.NewManager(session.NewMemoryStore(), time.Hour)
	runs, err := m.EnableAgentRuns()
	if err != nil {
		t.Fatal(err)
	}
	check := func(body string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		handle(w, httptest.NewRequest("POST", "/v1/tool-operations/authorize", strings.NewReader(body)), toolauth.Service{Runs: runs}, "local")
		if w.Code != want {
			t.Errorf("got %d, want %d", w.Code, want)
		}
	}
	checkTask := func(body string, withApproval bool, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/tool-operations/a2a-task", strings.NewReader(body))
		if withApproval {
			req.Header.Set(approval.Header, "unused")
		}
		handle(w, req, toolauth.Service{Runs: runs}, "local")
		if w.Code != want || strings.Contains(w.Body.String(), "private") {
			t.Errorf("unexpected task response %d, want %d", w.Code, want)
		}
	}
	checkTask("{}", false, 404)
	check("{}", 404)
	if runs.EnableToolAuthorization(5*time.Minute) == nil {
		t.Error("enabled without policy or audit storage")
	}
	runs.TrackPolicy(policy.NewEngine(policy.Config{Enabled: true, Mode: "enforce"}))
	runs.SetEventSink(func([]session.AgentEvent) error { return nil })
	if err = runs.EnableToolAuthorization(5 * time.Minute); err != nil {
		t.Fatal(err)
	}
	op := toolauth.NewRead("ar_"+rand.Text(), session.NodeID(rand.Text()), rand.Text(), "call")
	data, err := json.Marshal(toolauth.Request{Operation: op, Nonce: rand.Text()})
	if err != nil {
		t.Fatal(err)
	}
	observation := `{"operation_id":"` + op.OperationID + `","task_id":"private","number":1,"state":"TASK_STATE_WORKING"}`
	checkTask(observation, false, 403)
	checkTask(observation, true, 400)
	for _, body := range []string{"{}", observation + "{}", observation + strings.Repeat(" ", toolauth.MaxBody), `{"task_id":"first",` + observation[1:], `{"pinned":true,` + observation[1:]} {
		checkTask(body, false, 400)
	}
	q := string(data)
	check(q, 403)
	for _, body := range []string{q + "{}", q + strings.Repeat(" ", toolauth.MaxBody), `{"parent_id":null,` + q[1:], `{"operation":{},` + q[1:], strings.Replace(q, `"arguments":{`, `"arguments":{"approved":true,`, 1), strings.Replace(q, `"job_id"`, `"JOB_ID"`, 1)} {
		check(body, 400)
	}
}
