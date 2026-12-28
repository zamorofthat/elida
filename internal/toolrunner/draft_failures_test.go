//go:build unix

package toolrunner

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"elida/internal/session"
	"elida/internal/toolauth"
)

// Exhaust a disposable database, never the host filesystem.
func fillDraftDB(t *testing.T, db *sql.DB, trigger string) {
	t.Helper()
	if _, err := db.Exec("CREATE TABLE padding(data BLOB); CREATE TRIGGER fill BEFORE INSERT ON " + trigger + " BEGIN INSERT INTO padding VALUES(zeroblob(1048576)); END"); err != nil {
		t.Fatal(err)
	}
	var pages int
	if err := db.QueryRow("PRAGMA page_count").Scan(&pages); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA max_page_count=%d", pages)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO padding VALUES(zeroblob(1048576))"); err == nil || !strings.Contains(err.Error(), "full") {
		t.Fatal("did not hit SQLITE_FULL", err)
	}
}

func TestDraftStorageFailures(t *testing.T) {
	for _, step := range []string{"intent-full", "grant-full", "destination-full", "intent-ignored", "grant-ignored", "draft-ignored", "receipt-ignored", "unavailable"} {
		t.Run(step, func(t *testing.T) {
			f := newDraftFixture(t)
			op := f.propose(t)
			p := f.review(t, op)
			audit := f.audit.DB()
			target := f.db.db
			var setupErr error
			switch step {
			case "intent-full":
				fillDraftDB(t, audit, "agent_events WHEN NEW.kind='draft_intent'")
			case "grant-full":
				fillDraftDB(t, audit, "agent_events WHEN NEW.kind='draft_authorized'")
			case "destination-full":
				fillDraftDB(t, target, "drafts")
			case "intent-ignored", "grant-ignored", "receipt-ignored":
				kind := map[string]string{"intent-ignored": "draft_intent", "grant-ignored": "draft_authorized", "receipt-ignored": "draft_succeeded"}[step]
				_, setupErr = audit.Exec("CREATE TRIGGER skip BEFORE INSERT ON agent_events WHEN NEW.kind='" + kind + "' BEGIN SELECT RAISE(IGNORE); END")
			case "draft-ignored":
				_, setupErr = target.Exec("CREATE TRIGGER skip BEFORE INSERT ON drafts BEGIN SELECT RAISE(IGNORE); END")
			case "unavailable":
				setupErr = f.db.Close()
			}
			if setupErr != nil {
				t.Fatal(setupErr)
			}
			rec, err := p.Retry(t.Context())
			if err == nil {
				t.Error("silently accepted a missing write")
			}
			if step == "receipt-ignored" {
				f.rows(t, 1)
				f.events(t, op.OperationID, "draft_intent,draft_authorized")
			} else {
				f.rows(t, 0)
				if rec.Outcome == "succeeded" {
					t.Error("reported success without a draft")
				}
			}
			if step == "destination-full" {
				f.events(t, op.OperationID, "draft_intent,draft_authorized,draft_failed")
			}
			if _, err = p.Retry(t.Context()); err == nil {
				t.Fatal("retry after storage failure")
			}
		})
	}
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	c.cancel()
	return c.ReadCloser.Close()
}

func TestDraftCancelled(t *testing.T) {
	f := newDraftFixture(t)
	op := f.propose(t)
	p := f.review(t, op)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	transport := f.writer.client.Transport
	f.writer.client.Transport = draftTransport(func(r *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(r)
		if err == nil && strings.HasSuffix(r.URL.Path, "/authorize") {
			resp.Body = cancelOnClose{resp.Body, cancel}
		}
		return resp, err
	})
	rec, err := p.Retry(ctx)
	if err == nil || rec.Outcome != "canceled" || rec.RecordRef != "" {
		t.Fatal("canceled before dispatch", rec.Outcome, err)
	}
	f.rows(t, 0)
	f.events(t, op.OperationID, "draft_intent,draft_authorized,draft_canceled")
	got, err := f.writer.Reconcile(t.Context(), op.OperationID)
	if err != nil || got != rec {
		t.Fatal("lost cancellation", err)
	}
}

func TestDraftRequiresReview(t *testing.T) {
	f := newDraftFixture(t)
	op := f.propose(t)
	f.writer.client.Transport = draftTransport(func(r *http.Request) (*http.Response, error) {
		var q toolauth.Request
		if !strings.HasSuffix(r.URL.Path, "/authorize") || json.UnmarshalRead(r.Body, &q) != nil {
			t.Fatal("unexpected dispatch")
		}
		b, err := json.Marshal(toolauth.Decision{OperationID: op.OperationID, NodeID: op.NodeID, Decision: "allow", Binding: q.Binding(), ExpiresAt: time.Now().Add(time.Second)})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b))}, err
	})
	if _, err := f.writer.Dispatch(t.Context(), op); err == nil {
		t.Fatal("accepted direct unreviewed allow")
	}
	f.rows(t, 0)
}

func TestDraftReceiptBoundary(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	f := newDraftFixture(t)
	op := f.propose(t)
	p := f.review(t, op)
	post := func(rec toolauth.Receipt, want int) {
		t.Helper()
		data, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), "POST", f.writer.base+"/v1/tool-operations/receipt", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+draftToken)
		resp, err := f.writer.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != want {
			t.Fatalf("receipt status %d want %d", resp.StatusCode, want)
		}
	}
	rec := toolauth.Receipt{OperationID: op.OperationID, Outcome: "succeeded", RecordRef: rand.Text()}
	post(rec, 409)
	won, err := p.Retry(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	post(won, 204)
	post(rec, 409)
	post(toolauth.Receipt{OperationID: op.OperationID, Outcome: "canceled"}, 409)
	post(toolauth.Receipt{OperationID: op.OperationID, Outcome: "failed"}, 409)
	rec.RecordRef = "private-marker"
	post(rec, 400)
	if _, err = f.db.create(t.Context(), op, time.Now().Add(time.Second)); err == nil {
		t.Fatal("database permitted duplicate operation")
	}
	f.rows(t, 1)
	f.events(t, op.OperationID, "draft_intent,draft_authorized,draft_succeeded")
	var audit string
	if err = f.audit.DB().QueryRow(`SELECT group_concat(job_id||operation_id||root_id||node_id||parent_id||reason||profile||kind||runner_ref||record_ref) FROM agent_events`).Scan(&audit); err != nil {
		t.Fatal(err)
	}
	tree, ok := f.runs.Inspect(f.job, "issuer", "operator", false)
	if !ok {
		t.Fatal("missing run")
	}
	data, err := json.Marshal(tree)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"private-marker", draftToken, "dependency-review-v1", "Dependency review:", p.id, ".worker"} {
		if strings.Contains(audit+string(data), marker) || marker != ".worker" && strings.Contains(logs.String(), marker) {
			t.Fatal("private data reached evidence")
		}
	}
	if _, err = f.audit.DraftStatus(t.Context(), session.RunnerScope("another", "dev"), op.OperationID); err == nil {
		t.Fatal("another runner could read draft history")
	}
}

func TestDraftPrivatePath(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "draft #1?.db")
	db, err := OpenDrafts(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("draft permissions", err)
	}
	link := filepath.Join(dir, "alias.db")
	if err = os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err = OpenDrafts(link); err == nil {
		t.Fatal("followed symlink")
	}
	if err = os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = OpenDrafts(path); err == nil {
		t.Fatal("accepted exposed database")
	}
	if err = os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err = OpenDrafts(filepath.Join(dir, "other.db")); err == nil {
		t.Fatal("accepted exposed directory")
	}
}

func TestDraftExpiredGrant(t *testing.T) {
	f := newDraftFixture(t)
	p := f.review(t, f.propose(t))
	f.writer.client.Transport = draftTransport(func(r *http.Request) (*http.Response, error) {
		var q toolauth.Request
		if !strings.HasSuffix(r.URL.Path, "/authorize") || json.UnmarshalRead(r.Body, &q) != nil {
			t.Fatal("expired grant produced a receipt")
		}
		b, err := json.Marshal(toolauth.Decision{OperationID: q.Operation.OperationID, NodeID: q.Operation.NodeID, Decision: "allow", Binding: q.Binding(), ExpiresAt: time.Now().Add(-time.Second)})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b))}, err
	})
	if rec, err := p.Retry(t.Context()); err == nil || rec.Outcome != "" {
		t.Fatal("accepted expired grant")
	}
	f.rows(t, 0)
}
