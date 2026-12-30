//go:build darwin || linux

package toolrunner

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"elida/internal/mcpcatalog"
	"elida/internal/session"
	"elida/internal/toolauth"
)

// BenchmarkMCPRead compares the same live peer with and without ELIDA.
// Only a package test can access the transport directly. No inference or
// external policy time is included. Use -benchtime=100x for qualification.
func BenchmarkMCPRead(b *testing.B) {
	dir, err := os.MkdirTemp("/tmp", "mcp-bench-")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = os.RemoveAll(dir) })
	peer := filepath.Join(dir, "peer")
	build := exec.CommandContext(b.Context(), "go", "test", "-c", "-o", peer, "../../test/integration")
	if raw, buildErr := build.CombinedOutput(); buildErr != nil {
		b.Fatalf("build pinned fixture: %v %s", buildErr, raw)
	}
	if err = os.Chmod(peer, 0500); err != nil {
		b.Fatal(err)
	}
	binary, err := os.ReadFile(peer)
	if err != nil {
		b.Fatal(err)
	}
	entries := filepath.Join(dir, "entries")
	resource := filepath.Join(dir, "resource")
	data := []byte("read\n" + entries)
	if err = os.WriteFile(entries, nil, 0600); err != nil {
		b.Fatal(err)
	}
	if err = os.WriteFile(resource, data, 0400); err != nil {
		b.Fatal(err)
	}
	reg := mcpcatalog.Registration{ServerID: mcpcatalog.ServerID, Revision: 1, ProtocolVersion: mcpcatalog.ProtocolVersion, SchemaSHA256: mcpcatalog.SchemaDigest(), BinarySHA256: fmt.Sprintf("%x", sha256.Sum256(binary)), ResourceSHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	f := &draftFixture{dir: dir, reviewAll: true}
	f.start(b, "dev")
	b.Cleanup(func() { f.stop(b) })
	samples := map[string][]time.Duration{}
	var reader *Runner
	var binding mcpcatalog.Binding
	var receipt time.Duration
	terms := session.Terms{Model: "test", Tools: map[string]string{mcpcatalog.Tool: reg.SchemaSHA256}}
	for i := 0; i < b.N; i++ {
		if i%128 == 0 {
			if reader != nil {
				reader.Close()
			}
			grant, grantErr := f.runs.Start(session.AgentInitiator{Issuer: "issuer", Subject: "operator", Client: "dev", Runner: "local", Profile: "reader", MCPCatalog: reg}, time.Now().Add(time.Hour))
			if grantErr != nil {
				b.Fatal(grantErr)
			}
			raw := grant.JobID + ".reader"
			f.sess, err = f.manager.AcquireWithClient(session.NamedSessionID("dev", raw, ""), "test", "", "dev")
			if err != nil {
				b.Fatal(err)
			}
			f.sess.TouchAndRecord(1, "test")
			f.manager.CheckTerms(f.sess, terms, terms, true)
			f.sess.BeginAgentChat()(true)
			node, e := f.runs.RegisterNode(b.Context(), session.RunnerPrincipal{Runner: "local"}, session.RegisterRequest{JobID: grant.JobID, Ticket: grant.Ticket, SessionID: raw})
			if e != nil {
				b.Fatal(e)
			}
			start := time.Now()
			reader, err = NewMCPReader(b.Context(), MCPReaderConfig{Socket: filepath.Join(dir, "api.sock"), Token: draftToken, Job: grant.JobID, Node: node.NodeID, Registration: reg, Executable: peer, Resource: resource, Deliver: func(string) {}})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(reader.Close)
			samples["cold"] = append(samples["cold"], time.Since(start))
			binding, err = reader.MCPBinding()
			if err != nil {
				b.Fatal(err)
			}
			tr := reader.client.Transport
			reader.client.Transport = runnerTransport(func(q *http.Request) (*http.Response, error) {
				if q.URL.Path == "/v1/tool-operations/receipt" {
					sent := time.Now()
					defer func() { receipt = time.Since(sent) }()
				}
				return tr.RoundTrip(q)
			})
		}
		body := []byte("benchmark")
		const path = "/v1/messages"
		turn, turnErr := reader.Reserve(b.Context(), path, body)
		if turnErr != nil {
			b.Fatal(turnErr)
		}
		live, ok := f.manager.ClaimToolTurn(f.sess, turn.TurnID, "POST", path, body)
		if !ok || live == nil {
			b.Fatal("missing turn")
		}
		live.Finish(terms, "leg", "proposal", mcpcatalog.Tool)
		op := toolauth.NewMCPRead(reader.job, reader.node, turn.TurnID, "proposal", binding)
		client, ok := reader.mcp.(*mcpReader)
		if !ok {
			b.Fatal("missing managed reader")
		}
		direct := func() {
			start := time.Now()
			res, e := client.Read(b.Context(), binding, start.Add(2*time.Second))
			samples["direct"] = append(samples["direct"], time.Since(start))
			if e != nil || res.Status != "available" {
				b.Fatal("direct read", e)
			}
		}
		if i%2 == 0 {
			direct()
		}
		start := time.Now()
		_, err = reader.Dispatch(b.Context(), op)
		samples["challenge"] = append(samples["challenge"], time.Since(start))
		var pending *PendingReview
		if !errors.As(err, &pending) {
			b.Fatal("missing review", err)
		}
		start = time.Now()
		queue := f.queue.List()
		if len(queue) != 1 || !f.queue.ReviewAs(queue[0].ID, "issuer", "oidc:reviewer", true) {
			b.Fatal("review")
		}
		samples["synthetic-review"] = append(samples["synthetic-review"], time.Since(start))
		receipt = 0
		start = time.Now()
		rec, e := pending.Retry(b.Context())
		dispatch := time.Since(start)
		if e != nil || rec.Outcome != "succeeded" || receipt <= 0 {
			b.Fatal("reviewed read", e)
		}
		if i%2 != 0 {
			direct()
		}
		samples["dispatch"] = append(samples["dispatch"], dispatch)
		samples["receipt-headers"] = append(samples["receipt-headers"], receipt)
		samples["overhead"] = append(samples["overhead"], dispatch-samples["direct"][i])
	}
	b.StopTimer()
	raw, err := os.ReadFile(entries)
	if err != nil || bytes.Count(raw, []byte("\n")) != 2*b.N {
		b.Fatal("unexpected handler count", err)
	}
	b.ReportMetric(0, "ns/op")
	for name, d := range samples {
		if name == "cold" {
			b.ReportMetric(float64(len(d)), "cold-samples")
			if len(d) == 1 {
				b.ReportMetric(float64(d[0])/1e3, "cold-us")
				continue
			}
		}
		slices.Sort(d)
		b.ReportMetric(float64(d[(len(d)-1)/2])/1e3, name+"-p50-us")
		b.ReportMetric(float64(d[(95*len(d)-1)/100])/1e3, name+"-p95-us")
	}
}
