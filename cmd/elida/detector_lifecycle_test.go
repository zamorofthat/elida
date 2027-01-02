package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/session"
)

// Follow startup order: the end callback is registered before the policy engine exists.
func detectorApp(t *testing.T, history bool) *app {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Session.Timeout = 30 * time.Second
	cfg.Storage.Enabled = history
	if history {
		cfg.Storage.Path = filepath.Join(t.TempDir(), "test.db")
	}
	cfg.OCSF.Enabled = false
	cfg.Telemetry.Enabled = false
	cfg.Decision.Enabled = false
	cfg.Policy.Enabled = true
	cfg.Policy.Mode = "enforce"
	cfg.Policy.Preset = "standard"
	cfg.Policy.Rules = nil
	cfg.ApplyPolicyPreset()
	a := &app{cfg: cfg}
	a.initSessionStore()
	if history {
		a.initSQLiteStorage()
		t.Cleanup(func() { _ = a.sqliteStore.Close() })
	}
	a.initSessionEndCallback()
	if err := a.setupPolicyEngine(); err != nil {
		t.Fatal(err)
	}
	return a
}

func detectorTurn(a *app, s *session.Session) {
	s.Touch()
	a.policyEngine.Evaluate(policy.SessionMetrics{
		SessionID:    s.ID,
		StartTime:    s.StartTime,
		ResumeCount:  s.ResumeCount(),
		RequestTimes: s.GetRequestTimes(),
	})
}

func TestDetectorLifecycle(t *testing.T) {
	quietLogs(t)
	a := detectorApp(t, false)
	warm := func(id string) *session.Session {
		t.Helper()
		s := a.manager.GetOrCreate(id, "local", "client")
		for range 5 {
			detectorTurn(a, s)
		}
		if a.policyEngine.GetDetector(id) == nil {
			t.Fatal("standard preset did not start a detector")
		}
		return s
	}
	other := warm("active")
	live := a.policyEngine.GetDetector(other.ID)
	for _, end := range []string{"complete", "kill", "terminate"} {
		warm(end)
		switch end {
		case "complete":
			a.manager.Complete(end)
		case "kill":
			if !a.manager.Kill(end) {
				t.Fatal("kill failed")
			}
		case "terminate":
			if !a.manager.Terminate(end) {
				t.Fatal("termination failed")
			}
		}
		if a.policyEngine.GetDetector(end) != nil {
			t.Errorf("%s retained detector", end)
		}
		if a.policyEngine.GetDetector(other.ID) != live {
			t.Fatal("active session lost detector")
		}
	}
	a.manager.DrainActiveSessions()
	if a.policyEngine.GetDetector(other.ID) != nil {
		t.Error("shutdown retained detector")
	}
}

// ELIDA_DETECTOR_SOAK=1 runs 24 simulated hours without a restart. Measure
// heap after GC for comparison. Object lifetimes are the deterministic assertion.
func TestDetectorChurn(t *testing.T) {
	quietLogs(t)
	extended := os.Getenv("ELIDA_DETECTOR_SOAK") == "1"
	synctest.Test(t, func(t *testing.T) {
		a := detectorApp(t, false)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go a.manager.Run(ctx)
		synctest.Wait()
		const lanes = 200
		waves, turns := 10, 6
		if extended {
			waves, turns = 24*12, 75 // 200 sessions x 75 turns every five minutes
		}
		for wave := range waves {
			var sessions [lanes]*session.Session
			for i := range lanes {
				sessions[i] = a.manager.GetOrCreate(fmt.Sprintf("soak-%d-%d", i, wave), "local", "client")
			}
			for range turns {
				for _, s := range sessions {
					detectorTurn(a, s)
				}
				time.Sleep(4 * time.Second)
			}
			if a.policyEngine.GetDetector(sessions[0].ID) == nil {
				t.Fatalf("wave %d never started a detector", wave)
			}
			if !extended {
				time.Sleep(40 * time.Second)
			}
			synctest.Wait()
			if extended && (wave+1)%12 == 0 {
				runtime.GC()
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				t.Logf("hour=%d sessions=%d active=%d heap_bytes=%d", (wave+1)/12, (wave+1)*lanes, len(a.manager.ListActive()), m.HeapAlloc)
			}
		}
		time.Sleep(7 * time.Minute)
		synctest.Wait()
		if n := len(a.manager.ListAll()); n != 0 {
			t.Fatalf("%d sessions remain after cleanup", n)
		}
		retained := 0
		for wave := range waves {
			for i := range lanes {
				if a.policyEngine.GetDetector(fmt.Sprintf("soak-%d-%d", i, wave)) != nil {
					retained++
				}
			}
		}
		t.Logf("sessions=%d evaluations=%d retained=%d", waves*lanes, waves*lanes*turns, retained)
		if retained != 0 {
			t.Errorf("retained %d expired detectors", retained)
		}
	})
}

func TestDetectorReusedID(t *testing.T) {
	quietLogs(t)
	a := detectorApp(t, false)
	// Mimic an end callback that finishes exporting after the ID has been reused.
	old := a.manager.GetOrCreate("reused", "backend", "client")
	for range 5 {
		detectorTurn(a, old)
	}
	first := a.policyEngine.GetDetector(old.ID)
	old.SetState(session.Completed)
	replacement := session.NewSession(old.ID, "backend", "client")
	replacement.StartTime = old.StartTime.Add(time.Second)
	for range 5 {
		detectorTurn(a, replacement)
	}
	current := a.policyEngine.GetDetector(old.ID)
	if first == nil || current == nil || first == current {
		t.Fatal("detector shared across session instances")
	}
	cb := a.manager.GetSessionEndCallback()
	if cb == nil {
		t.Fatal("no end callback")
	}
	cb(old)
	detectorTurn(a, old)
	if a.policyEngine.GetDetector(old.ID) != current {
		t.Fatal("late callback removed live detector")
	}
}

func TestDetectorWithHistory(t *testing.T) {
	quietLogs(t)
	a := detectorApp(t, true)
	s := a.manager.GetOrCreate("history", "backend", "client")
	for range 5 {
		detectorTurn(a, s)
	}
	if a.policyEngine.GetDetector(s.ID) == nil {
		t.Fatal("missing live detector")
	}
	a.manager.Complete(s.ID)
	if rec, err := a.sqliteStore.GetSession(s.ID); err != nil || rec == nil || rec.RequestCount != 5 {
		t.Fatalf("session history missing: %v", err)
	}
	if a.policyEngine.GetDetector(s.ID) != nil {
		t.Fatal("detector retained after history export")
	}
}
