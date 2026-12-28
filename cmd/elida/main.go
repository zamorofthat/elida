package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"elida/internal/approval"
	"elida/internal/cli"
	"elida/internal/config"
	"elida/internal/control"
	"elida/internal/correlation"
	"elida/internal/decision/embedded"
	"elida/internal/decision/runner"
	"elida/internal/decision/scheduler"
	"elida/internal/fingerprint"
	"elida/internal/fleet"
	"elida/internal/identity"
	"elida/internal/instruction"
	"elida/internal/instructionstore"
	"elida/internal/panel"
	"elida/internal/pdp"
	"elida/internal/policy"
	"elida/internal/proxy"
	"elida/internal/redaction"
	"elida/internal/runnerapi"
	"elida/internal/session"
	"elida/internal/storage"
	"elida/internal/telemetry"
	"elida/internal/toolauth"
	"elida/internal/websocket"
)

// Version is set at build time via -ldflags "-X main.Version=..."
var Version = "dev"

// app holds all shared state for the ELIDA application.
// This replaces forward-declared variables and makes dependencies explicit.
type app struct {
	agentRuns    *session.AgentRuns
	runnerServer *runnerapi.Server
	approvals    *approval.Queue
	oidc         *identity.Verifier
	fleetManager *fleet.Fleet
	cfg          *config.Config
	configPath   string

	store      session.Store
	redisStore *session.RedisStore
	manager    *session.Manager

	sqliteStore *storage.SQLiteStore

	policyEngine        *policy.Engine
	instructionRegistry *instruction.Registry
	fingerprinter       *fingerprint.M3LiteScorer
	panel               *panel.Panel
	tp                  *telemetry.Provider
	ocsfEmitter         *telemetry.OCSFEmitter
	proxyCaptureBuf     *proxy.CaptureBuffer
	redactor            *redaction.PatternRedactor

	// Semantic injection detection (see decision.go). All nil when
	// decision.enabled is false; the provider alone is set when it started
	// degraded, so its status stays visible.
	decisionProvider  *embedded.Provider
	decisionScheduler *scheduler.Inline
	decisionRunner    *runner.Runner
	// decisionPipeline overrides the embedded provider's inference backend.
	// Nil in production (the pure-Go Hugot backend); tests set a fake.
	decisionPipeline embedded.PipelineFactory
	// decisionArch and decisionSIMD override the architecture and SIMD
	// facts the provider judges its capability on. Empty/nil in production
	// (the running binary's own); tests set them to pin a capability
	// independent of the host.
	decisionArch string
	decisionSIMD *bool
	// decisionSchedulerCfg is the configuration decisionScheduler was built
	// with, kept for inspection.
	decisionSchedulerCfg scheduler.Config
	// shadowCorr is the semantic runner's shadow correlator (Plan B D14),
	// nil unless correlation is enabled and the runner was built. It needs
	// no shutdown drain: Observe runs synchronously inside the runner (on
	// the request or the async-delivery goroutine), it owns no goroutines
	// or queues, and its in-memory state is meant to end with the process.
	// The decision drain, which delivers the last async results, runs
	// before the process exits, so nothing is left half-observed.
	shadowCorr *correlation.Engine

	proxyHandler   *proxy.Proxy
	wsHandler      *websocket.Handler
	settingsStore  *config.SettingsStore
	controlHandler *control.Handler

	proxyServer   *http.Server
	controlServer *http.Server
}

func main() {
	// The lifecycle commands of an installed ELIDA (init, start, status,
	// ...) live in internal/cli. Main declines anything that is not one of
	// them, so no arguments, flags and export-sessions reach the code below
	// exactly as they always have.
	if handled, code := cli.Main(os.Args[1:], Version, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}

	// Subcommands live before the top-level flag set: `elida export-sessions
	// ...` dispatches to its own flag.FlagSet and exits, rather than going
	// through the server startup path below.
	if len(os.Args) > 1 && os.Args[1] == "export-sessions" {
		if err := runExportSessions(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "export-sessions: %v\n", err)
			os.Exit(1)
		}
		return
	}

	configPath := flag.String("config", "configs/elida.yaml", "path to config file")
	listenAddr := flag.String("listen", "", "override listen address (e.g. :8082)")
	validateOnly := flag.Bool("validate", false, "validate config and exit")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("elida " + Version)
		return
	}

	// Load configuration
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "✗ Failed to load config: %s\n  %v\n", *configPath, err)
		os.Exit(1)
	}

	// CLI flag overrides config file and env var
	if *listenAddr != "" {
		cfg.Listen = *listenAddr
	}

	if *validateOnly {
		result := cfg.Validate()
		printValidationResult(*configPath, result)
		if !result.Valid {
			os.Exit(1)
		}
		os.Exit(0)
	}

	a := &app{cfg: cfg, configPath: *configPath}

	if err := config.ValidateSecurityConfig(cfg); err != nil {
		slog.Error("security configuration error", "error", err)
		os.Exit(1)
	}

	initLogging(cfg)

	// Surface non-fatal config advisories (e.g. capture-config incoherence).
	for _, w := range cfg.Validate().Warnings {
		slog.Warn("config advisory", "field", w.Field, "message", w.Message, "hint", w.Hint)
	}

	slog.Info("starting ELIDA",
		"version", Version,
		"listen", cfg.Listen,
		"backend", cfg.Backend,
		"session_store", cfg.Session.Store,
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.initEnterprise(ctx); err != nil {
		slog.Error("enterprise initialization failed", "error", err)
		os.Exit(1)
	}
	a.initSessionStore()
	a.initSQLiteStorage()
	a.initRedactor()
	a.initFingerprint()
	a.initPanel()
	a.initSessionEndCallback()
	a.initOCSF()
	a.initTelemetry()
	a.initPolicyEngine()
	a.initInstructionIntegrity()
	a.initDecision()
	a.logCorrelationSummary()

	// Enforce storage retention: one sweep now, then one per interval.
	if a.sqliteStore != nil {
		go a.sqliteStore.RunRetention(ctx, a.retentionPolicy(), storage.DefaultRetentionInterval)
	}

	// Start fingerprint periodic flush (crash-resilient baseline persistence)
	if a.fingerprinter != nil {
		go a.fingerprinter.Run(ctx)
	}

	a.initProxy()
	if a.cfg.Fleet.IsAgent() {
		go a.proxyHandler.RunFleet(ctx)
	}
	a.initWebSocket()
	a.initSettings()
	// settings.yaml's decision section, through the same mapping a settings
	// save uses (plan D9). Only an enforce refused for a threshold-set
	// mismatch is fatal, as it is in elida.yaml (see initDecision).
	if err := a.applyStartupDecisionSettings(); err != nil {
		slog.Error("startup failed", "error", err)
		os.Exit(1)
	}
	if err := a.initListeners(); err != nil {
		slog.Error("listener initialization failed", "error", err)
		os.Exit(1)
	}
	a.initControlAPI()
	// Finish installing agent lifecycle hooks before the first cleanup tick.
	go a.manager.Run(ctx)

	errChan := a.startServers()

	// Wait for shutdown signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errChan:
		slog.Error("server error", "error", err)
	case sig := <-sigChan:
		slog.Info("received shutdown signal", "signal", sig)
	}

	a.shutdown(cancel)
}

func initLogging(cfg *config.Config) {
	logLevel := slog.LevelInfo
	if cfg.Logging.Level == "debug" {
		logLevel = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(logOutput(), &slog.HandlerOptions{Level: logLevel})))
}

// serviceLogMaxBytes caps each of the two log files the background service
// keeps (the current one and the previous one).
const serviceLogMaxBytes = 25 << 20

// logOutput is where log records go: stdout, unless ELIDA_LOG_FILE names a
// file. The background service sets it, because a service's stdout would
// otherwise be a file that grows until the disk is full. An empty value
// counts as unset, like every ELIDA_* variable.
func logOutput() io.Writer {
	path := os.Getenv("ELIDA_LOG_FILE")
	if path == "" {
		return os.Stdout
	}
	w, err := cli.NewRotatingWriter(path, serviceLogMaxBytes)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot write the log to %s (%v); logging to stdout\n", path, err)
		return os.Stdout
	}
	return w
}

func (a *app) initSessionStore() {
	switch a.cfg.Session.Store {
	case "redis":
		var err error
		a.redisStore, err = session.NewRedisStore(session.RedisConfig{
			Addr:             a.cfg.Session.Redis.Addr,
			Password:         a.cfg.Session.Redis.Password,
			DB:               a.cfg.Session.Redis.DB,
			KeyPrefix:        a.cfg.Session.Redis.KeyPrefix,
			MigrationTimeout: a.cfg.Session.Redis.MigrationTimeout,
		}, a.cfg.Session.Timeout)
		if err != nil {
			slog.Error("failed to connect to Redis", "error", err)
			os.Exit(1)
		}
		a.store = a.redisStore
		slog.Info("using Redis session store", "addr", a.cfg.Session.Redis.Addr)
	default:
		a.store = session.NewMemoryStore()
		slog.Info("using in-memory session store")
	}

	killBlockConfig := session.KillBlockConfig{
		Mode:     session.KillBlockMode(a.cfg.Session.KillBlock.Mode),
		Duration: a.cfg.Session.KillBlock.Duration,
	}
	if killBlockConfig.Mode == "" {
		killBlockConfig.Mode = session.KillBlockUntilHourChange
	}

	a.manager = session.NewManagerWithKillBlock(a.store, a.cfg.Session.Timeout, killBlockConfig)
	if a.redisStore != nil {
		a.manager.SetPersistInterval(session.DefaultRedisPersistInterval)
	}
	slog.Info("session manager configured", "kill_block_mode", killBlockConfig.Mode, "kill_block_duration", killBlockConfig.Duration)
}

func (a *app) initSQLiteStorage() {
	if !a.cfg.Storage.Enabled {
		return
	}

	dataDir := filepath.Dir(a.cfg.Storage.Path)
	if err := os.MkdirAll(dataDir, 0750); err != nil {
		slog.Error("failed to create data directory", "error", err, "path", dataDir)
		os.Exit(1)
	}

	var err error
	a.sqliteStore, err = storage.NewSQLiteStore(a.cfg.Storage.Path)
	if err != nil {
		slog.Error("failed to initialize SQLite storage", "error", err)
		os.Exit(1)
	}
	if recovery := a.cfg.Storage.Recovery; recovery.Enabled {
		limit, err := recovery.ByteLimit()
		if err == nil {
			err = a.sqliteStore.EnableRecovery(recovery.Path, limit, recovery.Mode != "best_effort")
		}
		if err != nil {
			slog.Error("failed to initialize durable history recovery", "error", err)
			os.Exit(1)
		}
		a.manager.SetSessionAdmission(a.sqliteStore.CanStartSession)
	}
	policy := a.retentionPolicy()
	slog.Info("SQLite storage enabled", "path", a.cfg.Storage.Path,
		"retention_days", policy.HistoryDays, "event_retention_days", policy.EventDays)
	if policy.HistoryDays <= 0 {
		slog.Warn("storage.retention_days is 0 or less: session history is kept forever")
	}
	if policy.EventDays <= 0 {
		slog.Warn("event retention is 0 or less: the event log is kept forever")
	}
}

// retentionPolicy maps the storage config onto what the retention sweep
// enforces.
func (a *app) retentionPolicy() storage.RetentionPolicy {
	return storage.RetentionPolicy{
		HistoryDays: a.cfg.Storage.RetentionDays,
		EventDays:   a.cfg.Storage.EventRetentionDays(),
	}
}

func (a *app) initRedactor() {
	rcfg := redaction.Config{
		Enabled:          a.cfg.Storage.Redaction.Enabled,
		RedactPrivateIPs: a.cfg.Storage.Redaction.RedactPrivateIPs,
	}
	for _, p := range a.cfg.Storage.Redaction.CustomPatterns {
		rcfg.CustomPatterns = append(rcfg.CustomPatterns, redaction.PatternConfig{
			Name:        p.Name,
			Pattern:     p.Pattern,
			Replacement: p.Replacement,
		})
	}

	r, err := redaction.NewFromConfig(rcfg)
	if err != nil {
		slog.Error("failed to create redactor", "error", err)
		os.Exit(1)
	}
	a.redactor = r

	if a.cfg.Storage.Redaction.Enabled {
		slog.Info("redaction enabled", "patterns", len(redaction.DefaultPatterns())+len(a.cfg.Storage.Redaction.CustomPatterns))
	}
}

func (a *app) initFingerprint() {
	if !a.cfg.Fingerprint.Enabled || a.sqliteStore == nil {
		return
	}

	cfg := fingerprint.BaselineConfig{
		NEff:        a.cfg.Fingerprint.NEff,
		RidgeLambda: a.cfg.Fingerprint.RidgeLambda,
		WarmUp:      a.cfg.Fingerprint.WarmUp,
		Thresholds: fingerprint.Thresholds{
			Minor:     a.cfg.Fingerprint.Thresholds.Minor,
			Notable:   a.cfg.Fingerprint.Thresholds.Notable,
			Anomalous: a.cfg.Fingerprint.Thresholds.Anomalous,
			Severe:    a.cfg.Fingerprint.Thresholds.Severe,
		},
	}

	store, err := fingerprint.NewSQLiteBaselineStore(a.sqliteStore.DB())
	if err != nil {
		slog.Error("failed to initialize fingerprint store", "error", err)
		return
	}

	scorer, err := fingerprint.NewM3LiteScorerWithFlush(store, a.cfg.Fingerprint.Shadow, cfg, a.cfg.Fingerprint.FlushInterval)
	if err != nil {
		slog.Error("failed to initialize fingerprint scorer", "error", err)
		return
	}

	a.fingerprinter = scorer
	slog.Info("behavioral fingerprinting enabled",
		"shadow", a.cfg.Fingerprint.Shadow,
		"warm_up", cfg.WarmUp,
		"flush_interval", a.cfg.Fingerprint.FlushInterval,
	)
}

// initPanel seats the M3-lite scorer as the live member of the behavioral
// panel (weight 1.0, not shadowed — reproducing today's fingerprint scoring,
// see scoreFingerprint) and, when an artifact is configured, the tool-chain
// member C. C's posture is config-driven (panel.tool_chain_shadow /
// panel.tool_chain_weight) and defaults to shadow (observe only).
func (a *app) initPanel() {
	if a.fingerprinter == nil {
		return
	}
	a.panel = panel.NewPanel()
	a.panel.Seat(panel.NewM3LiteMember(a.fingerprinter), false, 1.0)

	// Seat the tool-chain member C, if configured. Shadow members are
	// assessed and reported but never affect RiskScore/Class, so the default
	// is behavior-preserving. Log-and-skip on a bad/missing artifact —
	// panel seating must never hard-fail startup (spec §8).
	if p := a.cfg.Panel.ToolChainArtifact; p != "" {
		art, err := panel.LoadToolChainArtifact(p)
		if err != nil {
			slog.Warn("tool-chain artifact not loaded; member not seated", "path", p, "error", err)
		} else {
			seatToolChain(a.panel, a.cfg.Panel, art)
			slog.Info("panel: tool-chain member seated", "version", art.GeneratedBy, "shadow", a.cfg.Panel.ToolChainShadow, "weight", a.cfg.Panel.ToolChainWeight)
		}
	}
}

func (a *app) initSessionEndCallback() {
	export := a.cfg.Storage.Enabled || a.cfg.Telemetry.Enabled || a.cfg.OCSF.Enabled || a.fingerprinter != nil || a.cfg.Decision.Enabled
	// Startup wires this callback before it constructs the policy engine.
	if !export && !a.cfg.Policy.Enabled {
		return
	}

	a.manager.SetSessionEndCallback(func(sess *session.Session) {
		// A kill report carries the generation from before a concurrent resume.
		resumes := sess.ResumeCount()
		if !export {
			if a.policyEngine != nil {
				a.policyEngine.ReleaseSession(sess.ID, sess.StartTime, resumes)
			}
			return
		}

		// Release the session from the semantic runner first, so a late
		// async result is dropped rather than recorded onto a session whose
		// record is being built below.
		if a.decisionRunner != nil {
			a.decisionRunner.Unbind(sess)
		}

		snap := sess.Snapshot()
		var endTime time.Time
		if snap.EndTime != nil {
			endTime = *snap.EndTime
		} else {
			endTime = time.Now()
		}
		record := storage.SessionRecord{
			ID:           snap.ID,
			State:        snap.State.String(),
			StartTime:    snap.StartTime,
			EndTime:      endTime,
			DurationMs:   endTime.Sub(snap.StartTime).Milliseconds(),
			RequestCount: snap.RequestCount,
			BytesIn:      snap.BytesIn,
			BytesOut:     snap.BytesOut,
			TokensIn:     snap.TokensIn,
			TokensOut:    snap.TokensOut,
			TokensCached: snap.TokensCached,
			Backend:      snap.Backend,
			ClientAddr:   snap.ClientAddr,
			Metadata:     snap.Metadata,

			CacheByBackend: snap.CacheByBackend,
			// Shadow decisions carry no content, so redaction does not
			// apply to them.
			SemanticShadow: storage.SemanticShadowFromSession(snap.SemanticShadow),
			// Shadow correlation matches carry no content. Unbind above ran
			// before this snapshot, so no further match can land on sess.
			CorrelationShadow: storage.CorrelationShadowFromSession(snap.CorrelationShadow),
			// The failover record carries backend names, reasons and
			// counts, no content.
			LastTermsFinding:   snap.LastTermsFinding,
			Agreement:          snap.Agreement,
			FailoverEvents:     snap.FailoverEvents,
			TranslationDropped: snap.TranslationDropped,
		}

		a.enrichRecordFromPolicy(&record, snap.ID, snap.StartTime)
		a.enrichRecordFromCaptureBuffer(&record, snap.ID)
		a.redactRecord(&record)
		res := a.scoreFingerprint(&snap)
		// The opinions are content-free (panelOpinions) and are recorded
		// whether or not the session was scored, so a warm-up session still
		// shows which members were seated and how they judged it.
		record.PanelOpinions = res.Opinions
		if res.Scored {
			record.FingerprintDistance = res.Distance
			record.FingerprintBucket = res.Bucket
			record.FingerprintClass = res.Class
		}
		// The record now owns a copy of the evidence and fingerprint scoring
		// has finished updating risk. Retire the live state before slow I/O
		// so a resumed request cannot re-export the previous finding.
		if a.policyEngine != nil {
			a.policyEngine.ReleaseSession(sess.ID, sess.StartTime, resumes)
		}
		integrity := a.persistToSQLite(&record, &snap)
		a.exportToTelemetry(&record, &snap, endTime, integrity)
	})
}

// enrichRecordFromPolicy adds the policy engine's captures, violations (with
// their representative semantic metadata) and per-decision semantic records
// for the ending session to its record.
//
// Only this session instance's violations and decision records are added.
// A violation that last fired before start was carried over by a retained
// block/terminate entry from an earlier session with the same ID; it is
// skipped here, at the source, so neither SQLite events nor the OTEL/OCSF
// export (which are built from this record) report it again for a session
// whose requests were all refused. SQLite history still holds it:
// SaveSession carries it from the stored row.
func (a *app) enrichRecordFromPolicy(record *storage.SessionRecord, sessionID string, start time.Time) {
	if a.policyEngine == nil {
		return
	}
	flagged := a.policyEngine.GetFlaggedSession(sessionID)
	if flagged == nil {
		return
	}
	slog.Debug("found flagged session for history", "session_id", sessionID, "captures", len(flagged.CapturedContent), "violations", len(flagged.Violations))
	for _, cap := range flagged.CapturedContent {
		record.CapturedContent = append(record.CapturedContent, storage.CapturedRequest{
			Timestamp:    cap.Timestamp,
			Method:       cap.Method,
			Path:         cap.Path,
			RequestBody:  cap.RequestBody,
			ResponseBody: cap.ResponseBody,
			StatusCode:   cap.StatusCode,
		})
	}
	for _, v := range flagged.Violations {
		if !v.ForSessionSave(start) {
			continue
		}
		record.Violations = append(record.Violations, storage.Violation{
			RuleName:      v.RuleName,
			Description:   v.Description,
			Severity:      string(v.Severity),
			MatchedText:   v.MatchedText,
			Action:        v.Action,
			EventCategory: v.EventCategory,
			FrameworkRef:  v.FrameworkRef,
			Frameworks:    v.Frameworks,
			SourceRole:    v.SourceRole,
			// The severity the engine shows while the session is live.
			EffectiveSeverity: string(v.EffectiveSeverity),
			EvidenceOnly:      v.EvidenceOnly,
			EventID:           v.EventID,
			Timestamp:         v.Timestamp,
			// Decision metadata carries no content, so it needs no redaction.
			Semantic: storage.SemanticEvidenceFromPolicy(v.Semantic),
			Anomaly:  v.Anomaly,
			// Match evidence carries no content either.
			Correlation: storage.CorrelationEvidenceFromPolicy(v.Correlation),
		})
	}
	// Same ending-instance rule as the violations above. The records carry
	// no content, so they need no redaction.
	record.SemanticDecisions = storage.SemanticDecisionsFromPolicy(flagged.SemanticDecisions, start)
	record.SemanticDecisionsDropped = flagged.SemanticDecisionsDropped
}

func (a *app) enrichRecordFromCaptureBuffer(record *storage.SessionRecord, sessionID string) {
	if a.proxyCaptureBuf == nil || !a.proxyCaptureBuf.HasContent(sessionID) {
		return
	}
	// A flagged session already has the policy engine's captures, cut to the
	// engine's own limit; the buffer has every forwarded request at
	// storage.max_capture_size. Keep the fuller copy of each.
	var all []storage.CapturedRequest
	for _, c := range a.proxyCaptureBuf.GetContent(sessionID) {
		all = append(all, storage.CapturedRequest{
			Timestamp:    c.Timestamp,
			Method:       c.Method,
			Path:         c.Path,
			RequestBody:  c.RequestBody,
			ResponseBody: c.ResponseBody,
			StatusCode:   c.StatusCode,
		})
	}
	record.CapturedContent = storage.MergeCaptures(all, record.CapturedContent)
}

// redactRecord applies redaction to all sensitive fields in a session record
// before persistence. Must be called after enrichment, before SQLite write.
func (a *app) redactRecord(record *storage.SessionRecord) {
	if a.redactor == nil {
		return
	}
	for i := range record.CapturedContent {
		record.CapturedContent[i].RequestBody = a.redactor.RedactBody(record.CapturedContent[i].RequestBody)
		record.CapturedContent[i].ResponseBody = a.redactor.RedactBody(record.CapturedContent[i].ResponseBody)
	}
	for i := range record.Violations {
		record.Violations[i].MatchedText = a.redactor.Redact(record.Violations[i].MatchedText)
	}
}

// fingerprintResult is what one scoreFingerprint call produced.
//
// Distance, Bucket and Class are the M3-lite outputs the session record has
// always carried, and are meaningful only when Scored is true (the caller
// leaves the record's fields untouched otherwise, as before). Opinions is the
// eval surface: one entry per seated member, computed on every call — also
// during warm-up and for a shadow member, where there is no score to persist
// but the seating and each member's own judgement are still worth recording.
type fingerprintResult struct {
	Distance float64
	Bucket   string
	Class    string
	Scored   bool
	Opinions []storage.PanelOpinion
}

// scoreFingerprint routes session scoring through the behavioral panel.
// M3-lite is the only live member, so this reconstructs exactly the outputs
// the pre-panel implementation computed directly from a.fingerprinter: same
// warm-up no-op, same shadow persist-without-enforce, same risk points
// (source label = the driving member), the same OCSF findings (one per live
// member at notable+, which with M3-lite alone is the former single emit for
// a notable/anomalous/severe bucket), and the same single "fingerprint score"
// line — never one for a warm-up session.
//
// The per-member opinions it returns alongside them are content-free by
// construction (see panelOpinions), both in the record they are persisted on
// and in the attributes of that one log line.
func (a *app) scoreFingerprint(snap *session.Session) fingerprintResult {
	if a.panel == nil {
		return fingerprintResult{}
	}

	// Always ingest to update baselines (unchanged).
	if err := a.fingerprinter.Ingest(snap); err != nil {
		slog.Error("fingerprint ingest failed", "session_id", snap.ID, "error", err)
	}

	v := a.panel.Assess(panel.BuildFeatures(snap))
	res := fingerprintResult{Opinions: panelOpinions(v)}

	// Find the M3-lite member's opinion (the only member whose score the
	// session record carries). A member that did not sit, or that reported
	// nothing, yields the zero opinion with a nil Detail.
	op := opinionFor(v, "m3-lite")
	if op.Detail == nil {
		return res // warm-up: not enough data yet (unchanged, and unlogged)
	}

	res.Bucket, _ = op.Detail["bucket"].(string)
	res.Distance, _ = op.Detail["distance"].(float64)
	shadow, _ := op.Detail["shadow"].(bool)

	res.Class = v.Class // "" today; M3-lite doesn't set Class, so this falls through
	if res.Class == "" {
		res.Class = fingerprint.SessionClass(snap)
	}
	res.Scored = true

	slog.Info("fingerprint score",
		"session_id", snap.ID,
		"class", res.Class,
		"distance", res.Distance,
		"bucket", res.Bucket,
		"shadow", shadow,
		"panel_driver", v.Driver,
		"panel_risk", v.RiskScore,
		"members", res.Opinions,
	)

	if shadow {
		return res // shadow: score is persisted but never enforced
	}

	// Add risk points for notable+ scores
	points, source := riskPointsFromVerdict(v)
	if points > 0 && a.policyEngine != nil {
		a.policyEngine.AddExternalRiskPoints(snap.ID, points, source)
	}

	// Emit one OCSF 2004 finding per live member at notable+ (see
	// anomalyFindingMembers). With M3-lite the only live member — the
	// shipped posture — that is exactly the former single emit for a
	// notable/anomalous/severe bucket: same builder, same severity, same
	// backend. A member with no finding mapping yet emits nothing.
	if a.ocsfEmitter != nil {
		for _, name := range anomalyFindingMembers(v) {
			var finding telemetry.OCSFDetectionFinding
			switch name {
			case "m3-lite":
				finding = telemetry.BuildAnomalyDetection(snap.ID, res.Distance, res.Bucket, res.Class)
			case "tool-chain":
				// Only these three keys are read, each with a checked type
				// assertion, so nothing else a member puts in Detail can
				// reach a nozzle (same rule as panelOpinions).
				tc := opinionFor(v, name)
				pct, _ := tc.Detail["percentile"].(float64)
				ppl, _ := tc.Detail["perplexity"].(float64)
				classUsed, _ := tc.Detail["class_used"].(string)
				finding = telemetry.BuildToolChainAnomalyDetection(snap.ID, pct, ppl, classUsed, res.Class)
			default:
				continue
			}
			finding.Unmapped.Backend = snap.Backend
			a.ocsfEmitter.Emit(context.Background(), telemetry.OCSFClassDetectionFinding, finding.SeverityID, finding)
		}
	}

	return res
}

func (a *app) persistToSQLite(record *storage.SessionRecord, snap *session.Session) *storage.SDRIntegrity {
	if a.sqliteStore == nil {
		return nil
	}
	// Keep only the ordered trajectory, never tool arguments or results.
	calls := make([]storage.ToolCall, len(snap.ToolCallHistory))
	for i, rec := range snap.ToolCallHistory {
		calls[i] = storage.ToolCall{ToolName: rec.ToolName, ToolType: rec.ToolType, RequestID: rec.RequestID, Timestamp: rec.Timestamp}
	}
	integrity, err := a.sqliteStore.SaveSessionEnd(*record, snap.ToolCallCounts, calls)
	if err != nil {
		slog.Error("session history write incomplete", "session_id", record.ID, "error", err)
	}
	record.Integrity = integrity
	return integrity
}

func (a *app) exportToTelemetry(record *storage.SessionRecord, snap *session.Session, endTime time.Time, integrity *storage.SDRIntegrity) {
	if a.tp == nil {
		return
	}
	// Export if OTEL is enabled or OCSF emitter is attached
	if !a.tp.Enabled() && a.ocsfEmitter == nil {
		return
	}
	a.tp.ExportSessionRecord(context.Background(), a.telemetryRecord(record, snap, endTime, integrity))
}

// telemetrySemantic converts stored semantic metadata for export. The fields
// are listed explicitly rather than converted, so storage and telemetry can
// evolve their mirror types independently.
func telemetrySemantic(s *storage.SemanticEvidence) *telemetry.SemanticMetadata {
	if s == nil {
		return nil
	}
	m := telemetry.SemanticMetadata{
		Signal: s.Signal, Probability: s.Probability, AuxProbability: s.AuxProbability, Vetoed: s.Vetoed,
		Model: s.Model, ModelVersion: s.ModelVersion, ModelChecksum: s.ModelChecksum, ThresholdSet: s.ThresholdSet,
		DecisionID: s.DecisionID, Transform: s.Transform, TransformDepth: s.TransformDepth,
		WindowStartByte: s.WindowStartByte, WindowEndByte: s.WindowEndByte, CoverageComplete: s.CoverageComplete,
		ExecutionMode: s.ExecutionMode, ProtectionScope: s.ProtectionScope,
	}
	return &m
}

// telemetryCorrelation converts stored match evidence for export. Fields
// are listed explicitly, as in telemetrySemantic; EventCount is the full
// list length before the exporter's cap.
func telemetryCorrelation(c *storage.CorrelationEvidence) *telemetry.CorrelationMetadata {
	if c == nil {
		return nil
	}
	return &telemetry.CorrelationMetadata{
		MatchID: c.MatchID, Rule: c.Rule, Shape: c.Shape, Mode: c.Mode,
		EventCount: len(c.EventIDs),
		Categories: append([]string(nil), c.Categories...),
		FirstEvent: c.FirstEvent, LastEvent: c.LastEvent,
		EventIDs: append([]string(nil), c.EventIDs...),
	}
}

// telemetryRecord is telemetryRecordFrom with the operator's export switches
// applied. Shadow semantic decisions are exported only when
// telemetry.semantic_shadow_logs is true; otherwise the list is dropped here,
// so the default export is unchanged.
func (a *app) telemetryRecord(record *storage.SessionRecord, snap *session.Session, endTime time.Time, integrity *storage.SDRIntegrity) telemetry.SessionRecord {
	tr := telemetryRecordFrom(record, snap, endTime, integrity)
	if !a.cfg.Telemetry.SemanticShadowLogs {
		tr.SemanticShadow = nil
	}
	return tr
}

// telemetryRecordFrom builds the telemetry export record from the stored
// record. It is pure, so the content-free guarantee is testable without an
// exporter. The record's violations are already limited to the ending
// session instance (enrichRecordFromPolicy).
func telemetryRecordFrom(record *storage.SessionRecord, snap *session.Session, endTime time.Time, integrity *storage.SDRIntegrity) telemetry.SessionRecord {
	telemRecord := telemetry.SessionRecord{
		SessionID:    snap.ID,
		State:        snap.State.String(),
		Backend:      snap.Backend,
		ClientAddr:   snap.ClientAddr,
		DurationMs:   endTime.Sub(snap.StartTime).Milliseconds(),
		RequestCount: snap.RequestCount,
		BytesIn:      snap.BytesIn,
		BytesOut:     snap.BytesOut,
		CaptureCount: len(record.CapturedContent),
		TokensIn:     snap.TokensIn,
		TokensOut:    snap.TokensOut,

		CacheByBackend: snap.CacheByBackend,
	}
	if integrity != nil {
		telemRecord.SDRRootHash = integrity.RootHash
		telemRecord.SDRAlgorithm = integrity.Algorithm
		telemRecord.SDRCanonicalizationVersion = integrity.CanonicalizationVersion
		telemRecord.SDREventCount = integrity.EventCount
	}
	for _, v := range record.Violations {
		telemRecord.Violations = append(telemRecord.Violations, telemetry.Violation{
			RuleName:      v.RuleName,
			Description:   v.Description,
			Severity:      v.Severity,
			MatchedText:   v.MatchedText,
			Action:        v.Action,
			EventCategory: v.EventCategory,
			FrameworkRef:  v.FrameworkRef,
			Frameworks:    v.Frameworks,
			SourceRole:    v.SourceRole,
			EvidenceOnly:  v.EvidenceOnly,
			EventID:       v.EventID,
			Anomaly:       v.Anomaly,
			Semantic:      telemetrySemantic(v.Semantic),
			Correlation:   telemetryCorrelation(v.Correlation),
		})
	}
	for _, d := range record.SemanticDecisions {
		// Defense in depth, repeating enrichRecordFromPolicy's filter: a
		// decision stamped before this session instance started (for example,
		// on an entry for a reused ID that was not released) belongs to an
		// earlier session. A retained entry holds none; policy clears them.
		if !d.Timestamp.IsZero() && d.Timestamp.Before(snap.StartTime) {
			continue
		}
		var m telemetry.SemanticMetadata
		if p := telemetrySemantic(&d.Evidence); p != nil {
			m = *p
		}
		telemRecord.SemanticDecisions = append(telemRecord.SemanticDecisions, telemetry.SemanticDecision{
			EventID: d.EventID, RuleName: d.RuleName, EventCategory: d.EventCategory, Severity: d.Severity,
			SourceRole: d.SourceRole, MessageIndex: d.MessageIndex, EvidenceOnly: d.EvidenceOnly,
			WouldContributePoints: d.WouldContributePoints, Timestamp: d.Timestamp, Metadata: m,
		})
	}
	telemRecord.SemanticDecisionsDropped = record.SemanticDecisionsDropped
	for _, c := range record.CorrelationShadow {
		telemRecord.CorrelationShadow = append(telemRecord.CorrelationShadow, telemetry.CorrelationShadow{
			Timestamp: c.Timestamp, Severity: c.Severity,
			Metadata: telemetry.CorrelationMetadata{
				MatchID: c.MatchID, Rule: c.Rule, Shape: c.Shape, Mode: c.Mode, EventCount: len(c.EventIDs),
				Categories: append([]string(nil), c.Categories...), FirstEvent: c.FirstEvent, LastEvent: c.LastEvent,
				EventIDs: append([]string(nil), c.EventIDs...),
			},
		})
	}
	for _, s := range record.SemanticShadow {
		telemRecord.SemanticShadow = append(telemRecord.SemanticShadow, telemetry.SemanticShadow{
			Timestamp: s.Timestamp, SourceRole: s.SourceRole, MessageIndex: s.MessageIndex, LatencyMs: s.LatencyMs,
			Metadata: telemetry.SemanticMetadata{
				Signal: s.Signal, Probability: s.Probability, AuxProbability: s.AuxProbability, Vetoed: s.Vetoed,
				Model: s.Model, ModelVersion: s.ModelVersion, ModelChecksum: s.ModelChecksum, ThresholdSet: s.ThresholdSet,
				DecisionID: s.DecisionID, Transform: s.Transform, TransformDepth: s.TransformDepth,
				WindowStartByte: s.WindowStartByte, WindowEndByte: s.WindowEndByte, CoverageComplete: s.CoverageComplete,
				ExecutionMode: s.ExecutionMode, ProtectionScope: s.ProtectionScope,
			},
		})
	}
	for _, c := range record.CapturedContent {
		telemRecord.Captures = append(telemRecord.Captures, telemetry.CapturedRequest{
			Timestamp:    c.Timestamp.Format(time.RFC3339),
			Method:       c.Method,
			Path:         c.Path,
			RequestBody:  c.RequestBody,
			ResponseBody: c.ResponseBody,
			StatusCode:   c.StatusCode,
		})
	}
	return telemRecord
}

func (a *app) initOCSF() {
	if !a.cfg.OCSF.Enabled {
		return
	}
	var err error
	a.ocsfEmitter, err = telemetry.NewOCSFEmitter(a.cfg.OCSF)
	if err != nil {
		slog.Warn("OCSF emitter initialization failed", "error", err)
		return
	}
	if a.ocsfEmitter != nil {
		slog.Info("OCSF native transport enabled")
	}
}

func (a *app) initTelemetry() {
	// Create provider if OTEL is enabled OR if we need it to host the OCSF emitter
	if !a.cfg.Telemetry.Enabled && a.ocsfEmitter == nil {
		return
	}

	if a.cfg.Telemetry.Enabled {
		var err error
		a.tp, err = telemetry.NewProvider(telemetry.Config{
			Enabled:        a.cfg.Telemetry.Enabled,
			Exporter:       a.cfg.Telemetry.Exporter,
			Endpoint:       a.cfg.Telemetry.Endpoint,
			ServiceName:    a.cfg.Telemetry.ServiceName,
			Insecure:       a.cfg.Telemetry.Insecure,
			CaptureContent: a.cfg.Telemetry.CaptureContent,
			MaxBodySize:    a.cfg.Telemetry.MaxBodySize,
		})
		if err != nil {
			slog.Warn("telemetry initialization failed, continuing without tracing", "error", err)
			a.tp = nil
		} else {
			slog.Info("telemetry enabled",
				"exporter", a.cfg.Telemetry.Exporter,
				"endpoint", a.cfg.Telemetry.Endpoint,
			)
		}
	}

	// If OTEL is disabled but OCSF is enabled, create a noop provider to host the emitter
	if a.tp == nil && a.ocsfEmitter != nil {
		a.tp = telemetry.NoopProvider()
	}

	// Wire OCSF emitter into provider
	if a.tp != nil && a.ocsfEmitter != nil {
		a.tp.SetOCSFEmitter(a.ocsfEmitter)
	}

	// Wire redactor into OCSF emitter and OTEL provider
	if a.ocsfEmitter != nil && a.redactor != nil {
		a.ocsfEmitter.SetRedactor(a.redactor)
	}
	if a.tp != nil && a.redactor != nil {
		a.tp.SetRedactor(a.redactor)
	}
}

func (a *app) initPolicyEngine() {
	if err := a.setupPolicyEngine(); err != nil {
		slog.Error("policy engine failed to start", "error", err)
		os.Exit(1)
	}
}

// setupPolicyEngine builds the policy engine. An enabled correlation block
// that cannot be built as configured is a startup error, like any other
// invalid security configuration: correlation must never be silently off
// while the operator believes it is running.
func (a *app) setupPolicyEngine() error {
	if !a.cfg.Policy.Enabled {
		if a.cfg.Correlation.Enabled {
			// Policy correlation reads the policy engine's violation and
			// tool events, so without one it is inert (wiring review M-8).
			// The semantic runner's shadow correlator does not depend on it
			// (Task 9 review M-1): decision is capped to shadow exactly
			// when policy is off.
			slog.Warn("correlation is enabled but policy.enabled is false: policy correlation (violations and tool activity) is inactive; shadow correlation of semantic decisions is active when decision is enabled")
		}
		return nil
	}
	if err := a.cfg.Correlation.Validate(); err != nil {
		return err
	}
	// The effective block: the configured rules and taxonomy plus the
	// built-in chains when builtin_chains is set (Plan B Task 10).
	cc := a.cfg.Correlation.Effective()
	if cc.Enabled {
		logTaxonomyWarnings(cc.TaxonomyConfig)
	}
	policyRules := make([]policy.Rule, len(a.cfg.Policy.Rules))
	for i, r := range a.cfg.Policy.Rules {
		policyRules[i] = policy.Rule{
			Name:           r.Name,
			Type:           policy.RuleType(r.Type),
			Target:         policy.RuleTarget(r.Target),
			Threshold:      r.Threshold,
			ThresholdFloat: r.ThresholdFloat,
			MinSamples:     r.MinSamples,
			Patterns:       r.Patterns,
			Severity:       policy.Severity(r.Severity),
			Description:    r.Description,
			Action:         r.Action,
			Observe:        r.Observe,
			RedactMatch:    r.RedactMatch,
			Frameworks:     r.Frameworks,
		}
	}

	riskThresholds := make([]policy.RiskThreshold, len(a.cfg.Policy.RiskLadder.Thresholds))
	for i, t := range a.cfg.Policy.RiskLadder.Thresholds {
		riskThresholds[i] = policy.RiskThreshold{
			Score:        t.Score,
			Action:       policy.RiskLadderAction(t.Action),
			ThrottleRate: t.ThrottleRate,
		}
	}

	a.policyEngine = policy.NewEngine(policy.Config{
		Enabled:        a.cfg.Policy.Enabled,
		Mode:           a.cfg.Policy.Mode,
		CaptureContent: a.cfg.Policy.CaptureContent,
		MaxCaptureSize: a.cfg.Policy.MaxCaptureSize,
		Rules:          policyRules,
		RiskLadder: policy.RiskLadderConfig{
			Enabled:    a.cfg.Policy.RiskLadder.Enabled,
			Thresholds: riskThresholds,
		},
		Correlation: policy.CorrelationConfig{
			Enabled:        cc.Enabled,
			Rules:          cc.Rules,
			Limits:         cc.Limits(),
			TaxonomyConfig: cc.TaxonomyConfig,
		},
	})

	// Wire anomaly callback for real-time OCSF 2004 emission
	a.policyEngine.SetAnomalyCallback(func(sessionID string, v policy.Violation, _ *policy.SessionDetector) {
		if a.ocsfEmitter == nil {
			return
		}
		finding := telemetry.BuildAnomalyAlert(sessionID, v)
		a.ocsfEmitter.Emit(context.Background(), telemetry.OCSFClassDetectionFinding, finding.SeverityID, finding)
	})

	slog.Info("policy engine enabled", "rules", len(policyRules))
	return nil
}

// toolLaneDrainLimit caps how long shutdown waits for the tool lane
// (policy.Engine.CloseToolLane). Like the semantic drain it also keeps
// decisionDrainReserveFraction of the remaining budget for the steps after
// it: a slow taxonomy loses the tail of its correlation events, never the
// session drain or the telemetry flush.
const toolLaneDrainLimit = 10 * time.Second

// shutdownToolLane closes the policy engine's tool lane under its own
// sub-deadline.
func (a *app) shutdownToolLane(ctx context.Context) {
	if a.policyEngine == nil {
		return
	}
	drainCtx, cancel := drainContext(ctx, toolLaneDrainLimit)
	defer cancel()
	if err := a.policyEngine.CloseToolLane(drainCtx); err != nil {
		slog.Warn("tool-call correlation not drained before shutdown; queued batches abandoned", "error", err)
	}
}

// logTaxonomyWarnings logs, once at startup, each non-fatal finding about
// the tool-call taxonomy (today: a compiled program over the soft limit),
// with its instruction count and estimated worst-case cost per call. The
// configuration has already been validated.
func logTaxonomyWarnings(cfg correlation.TaxonomyConfig) {
	tx, err := correlation.NewTaxonomy(cfg)
	if err != nil || tx == nil {
		return
	}
	for _, w := range tx.Warnings() {
		slog.Warn("correlation tool taxonomy is expensive to evaluate",
			"field", "correlation."+w.Field,
			"instructions", tx.Instructions(),
			"soft_limit", correlation.WarnTaxonomyInstructions,
			"max_argument_bytes", tx.MaxArgumentBytes(),
			"estimated_worst_case_per_call", correlation.EstimatedWorstCaseCost(tx.Instructions(), tx.MaxArgumentBytes()).Round(time.Millisecond).String(),
			"message", w.Message,
		)
	}
}

// shadowCorrelator builds the semantic runner's shadow correlator (Plan B
// D14): a correlation engine of its own, from the same correlation rules
// and limits as the policy engine's correlator but never shared with it, so
// shadow evidence can never complete a policy match or become a violation.
// It returns nil only when correlation is disabled. It does not need the
// policy engine: with policy.enabled false, decision is capped to shadow,
// exactly the mode this correlator serves. An invalid correlation block
// fails startup like any invalid security configuration (setupPolicyEngine
// validates it when the policy engine runs; it is validated here when not).
// It reads the effective block, so the built-in chains apply here too.
func (a *app) shadowCorrelator() (*correlation.Engine, error) {
	if !a.cfg.Correlation.Enabled {
		return nil, nil
	}
	if a.policyEngine == nil {
		if err := a.cfg.Correlation.Validate(); err != nil {
			return nil, err
		}
	}
	cc := a.cfg.Correlation.Effective()
	eng, err := correlation.New(cc.Rules, cc.Limits())
	if err != nil {
		return nil, fmt.Errorf("invalid correlation configuration for the shadow correlator: %w", err)
	}
	return eng, nil
}

// logCorrelationSummary logs one content-free line describing temporal
// correlation as started: the rules (count, shapes, mode per rule), the
// limits, whether policy correlation runs, whether the semantic runner has
// a shadow correlator, the tool taxonomy and the tool-lane bounds. It
// describes the engines already built (the policy engine's correlator and
// taxonomy, else the shadow correlator) and builds nothing itself. Rule
// names are operator configuration; no tool glob, argument pattern or
// traffic content is logged. Per-rule enforce WARNs and taxonomy cost WARNs
// are logged separately. The taxonomy count is the effective one (built-in
// entries included when builtin_chains is set), and builtin_chains says
// whether the preset is on.
func (a *app) logCorrelationSummary() {
	cc := a.cfg.Correlation.Effective()
	if !cc.Enabled {
		slog.Info("temporal correlation disabled")
		return
	}
	var rules []correlation.Rule
	var tx *correlation.Taxonomy
	if a.policyEngine != nil {
		rules, tx = a.policyEngine.CorrelationSetup()
	} else if a.shadowCorr != nil {
		rules = a.shadowCorr.Rules()
	} else {
		return // neither correlator runs; setupPolicyEngine already warned
	}
	var repeated, sequence int
	modes := make([]string, 0, len(rules))
	for _, r := range rules {
		switch r.Shape {
		case correlation.ShapeRepeated:
			repeated++
		case correlation.ShapeSequence:
			sequence++
		}
		modes = append(modes, r.Name+":"+string(r.Mode))
	}
	instructions, maxArgs, warnings := 0, correlation.DefaultMaxArgumentBytes, 0
	if tx != nil {
		instructions, maxArgs, warnings = tx.Instructions(), tx.MaxArgumentBytes(), len(tx.Warnings())
	}
	slog.Info("temporal correlation enabled",
		"rules", len(modes),
		"repeated_rules", repeated,
		"sequence_rules", sequence,
		"rule_modes", strings.Join(modes, ","),
		"policy_correlation", a.policyEngine != nil,
		"policy_mode", a.cfg.Policy.Mode,
		"max_history_events", cc.MaxHistoryEvents,
		"max_sessions", cc.MaxSessions,
		"shadow_correlator", a.shadowCorr != nil,
		"builtin_chains", cc.BuiltinChains,
		"tool_categories", len(cc.ToolCategories),
		"taxonomy_instructions", instructions,
		"max_argument_bytes", maxArgs,
		"taxonomy_warnings", warnings,
		"tool_lane_workers", policy.ToolLaneWorkers,
		"tool_queue_per_worker", policy.ToolQueuePerWorker,
		"tool_batches_per_session", policy.MaxToolBatchesPerSession,
		"tool_queue_bytes", policy.MaxToolQueueBytes,
		"tool_calls_per_batch", policy.MaxToolCallsPerBatch,
		"tool_call_ids_per_session", policy.MaxToolCallIDsPerSession,
	)
}

// warnRulesBlockingOutsideNarrowSet logs, by rule name only, the block-action
// rules that no longer refuse a request.
func warnRulesBlockingOutsideNarrowSet(rules []instruction.Rule) {
	if names := instruction.RulesBlockingOutsideNarrowSet(rules); len(names) > 0 {
		slog.Warn("instruction rules set to block no longer refuse requests; they raise the session's risk score instead. Only instruction_pipe_to_shell and instruction_hidden_* rules can refuse. Move any curl|sh or wget|sh pattern into a rule named instruction_pipe_to_shell to keep refusing on it.",
			"rules", names)
	}
}

func (a *app) initInstructionIntegrity() {
	if !a.cfg.Policy.Enabled || !a.cfg.Policy.InstructionIntegrity.Enabled {
		return
	}
	if a.sqliteStore == nil {
		slog.Warn("instruction integrity requires storage, skipping")
		return
	}

	iiCfg := a.cfg.Policy.InstructionIntegrity
	var instrRules []instruction.Rule
	for _, r := range iiCfg.Rules {
		instrRules = append(instrRules, instruction.Rule{
			Name:     r.Name,
			Patterns: r.Patterns,
			Severity: r.Severity,
			Action:   r.Action,
		})
	}

	warnRulesBlockingOutsideNarrowSet(instrRules)

	scanner, err := instruction.NewScanner(instrRules)
	if err != nil {
		slog.Error("failed to create instruction scanner", "error", err)
		return
	}

	adapter := instructionstore.NewSQLiteAdapter(a.sqliteStore)
	a.instructionRegistry = instruction.NewRegistry(scanner, adapter, iiCfg.AsyncQueueSize)
	if a.redactor != nil {
		a.instructionRegistry.SetRedactor(a.redactor)
	}

	a.instructionRegistry.SetChangedSinceLastSeen(iiCfg.ChangedSinceLastSeen)
	pathVersionsLoaded := true
	if err := a.instructionRegistry.LoadPathVersions(); err != nil {
		pathVersionsLoaded = false
		slog.Warn("failed to load instruction path versions; the first new version of each path after this start has an unknown diff", "error", err)
	}
	slog.Info("instruction provenance",
		"session_header", a.cfg.Session.Header,
		"claude_code_header", true,
		"changed_since_last_seen", iiCfg.ChangedSinceLastSeen,
		"path_versions_loaded", pathVersionsLoaded,
		"note", "sessions identified by neither header are tracked but produce no change findings",
	)

	slog.Info("instruction integrity enabled",
		"tracked_types", iiCfg.TrackedTypes,
		"rules", len(instrRules),
		"shape_detection", iiCfg.ShapeDetection,
	)
}

// initEnterprise fails before either listener starts. The proxy and control
// handlers must share the same process-local queue.
func (a *app) initEnterprise(ctx context.Context) error {
	if err := a.cfg.ValidateEnterprise(); err != nil {
		return err
	}
	var err error
	if c := a.cfg.Control.Auth.OIDC; c.Enabled {
		a.oidc, err = identity.New(ctx, c)
		if err != nil {
			return err
		}
	}
	if a.cfg.Fleet.IsManager() {
		a.fleetManager, err = fleet.New(a.cfg.Fleet)
		if err != nil {
			return err
		}
	}
	if a.approvals = approval.New(a.cfg.Approvals); a.approvals != nil {
		go a.approvals.Run(ctx)
	}
	return nil
}

func (a *app) initProxy() {
	var err error
	var proxyOpts []proxy.ProxyOption
	if a.approvals != nil {
		proxyOpts = append(proxyOpts, proxy.WithApprovals(a.approvals))
	}
	if a.tp != nil {
		proxyOpts = append(proxyOpts, proxy.WithTelemetry(a.tp))
	}
	if a.policyEngine != nil {
		proxyOpts = append(proxyOpts, proxy.WithPolicyEngine(a.policyEngine))
	}
	if a.instructionRegistry != nil {
		proxyOpts = append(proxyOpts, proxy.WithInstructionRegistry(a.instructionRegistry))
	}
	if a.redactor != nil {
		proxyOpts = append(proxyOpts, proxy.WithRedactor(a.redactor))
	}
	if a.decisionRunner != nil {
		proxyOpts = append(proxyOpts, proxy.WithSemanticAssessor(
			semanticAssessorFunc(a.decisionRunner.AssessPolicyMessages)))
	}
	a.proxyHandler, err = proxy.New(a.cfg, a.store, a.manager, proxyOpts...)
	if err != nil {
		slog.Error("failed to create proxy", "error", err)
		os.Exit(1)
	}

	if a.sqliteStore != nil {
		a.proxyHandler.SetStorage(a.sqliteStore)
	}

	if fc := proxy.BuildFailoverController(a.cfg.Failover, a.proxyHandler.GetRouter()); fc != nil {
		a.proxyHandler.SetFailoverController(fc)
		slog.Info("failover enabled", "max_retries", a.cfg.Failover.MaxRetries, "fallback_order", a.cfg.Failover.FallbackOrder)
	}

	a.proxyCaptureBuf = a.proxyHandler.GetCaptureBuffer()
}

func (a *app) initWebSocket() {
	if !a.cfg.WebSocket.Enabled {
		return
	}

	a.wsHandler = websocket.NewHandler(
		&a.cfg.WebSocket,
		a.cfg.Session.Header,
		a.manager,
		a.proxyHandler.GetRouter(),
	)
	a.proxyHandler.SetWebSocketHandler(a.wsHandler)

	if a.policyEngine != nil {
		a.wsHandler.SetPolicyEngine(a.policyEngine)
		slog.Info("WebSocket policy scanning enabled",
			"scan_text_frames", a.cfg.WebSocket.ScanTextFrames,
		)
	}

	if a.sqliteStore != nil {
		a.wsHandler.SetVoiceSessionCallbacks(
			nil,
			func(wsSession *session.Session, vs *websocket.VoiceSession) {
				snap := vs.Snapshot()
				record := storage.VoiceSessionRecord{
					ID:              snap.ID,
					ParentSessionID: snap.ParentSessionID,
					State:           snap.State.String(),
					StartTime:       snap.StartTime,
					AnswerTime:      snap.AnswerTime,
					EndTime:         snap.EndTime,
					DurationMs:      snap.Duration().Milliseconds(),
					AudioDurationMs: snap.AudioDurationMs,
					TurnCount:       snap.TurnCount,
					Model:           snap.Model,
					Voice:           snap.Voice,
					Language:        snap.Language,
					AudioBytesIn:    snap.AudioBytesIn,
					AudioBytesOut:   snap.AudioBytesOut,
					Metadata:        snap.Metadata,
				}

				if proto, ok := snap.Metadata["protocol"]; ok {
					record.Protocol = proto
				}

				for _, t := range snap.Transcript {
					record.Transcript = append(record.Transcript, storage.TranscriptEntry{
						Timestamp: t.Timestamp,
						Speaker:   t.Speaker,
						Text:      t.Text,
						IsFinal:   t.IsFinal,
						Source:    t.Source,
					})
				}

				if a.redactor != nil {
					for i := range record.Transcript {
						record.Transcript[i].Text = a.redactor.Redact(record.Transcript[i].Text)
					}
				}

				if err := a.sqliteStore.SaveVoiceSession(record); err != nil {
					slog.Error("failed to save voice session",
						"voice_session_id", snap.ID,
						"error", err,
					)
				} else {
					slog.Info("voice session CDR saved",
						"voice_session_id", snap.ID,
						"parent_session_id", snap.ParentSessionID,
						"transcript_entries", len(record.Transcript),
					)
				}
			},
		)
		slog.Info("voice session CDR persistence enabled")
	}

	slog.Info("WebSocket proxy enabled",
		"ping_interval", a.cfg.WebSocket.PingInterval,
		"max_message_size", a.cfg.WebSocket.MaxMessageSize,
	)
}

func (a *app) initSettings() {
	configDir := filepath.Dir(a.configPath)
	if err := os.MkdirAll(configDir, 0750); err != nil {
		slog.Warn("failed to create config directory for settings", "error", err, "path", configDir)
		return
	}
	var err error
	a.settingsStore, err = config.NewSettingsStoreFromConfig(a.cfg, configDir)
	if err != nil {
		slog.Warn("failed to initialize settings store", "error", err)
		return
	}
	slog.Info("settings store initialized", "path", filepath.Join(configDir, "settings.yaml"))
}

// Validate TLS before binding the runner socket. A fatal startup error
// after Listen would leave a stale socket that blocks the next launch.
func (a *app) initListeners() error {
	a.proxyServer = &http.Server{
		Addr:         a.cfg.Listen,
		Handler:      a.proxyHandler,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 0, // Disable for streaming
		IdleTimeout:  120 * time.Second,
	}

	if a.cfg.TLS.Enabled {
		tlsConfig, err := setupTLS(a.cfg.TLS)
		if err != nil {
			return fmt.Errorf("setting up TLS: %w", err)
		}
		a.proxyServer.TLSConfig = tlsConfig
		slog.Info("TLS enabled for proxy server")
	}

	if a.cfg.AgentControls.Mode != "observe" && a.cfg.AgentControls.Mode != "enforce" {
		return nil
	}
	tokens, err := a.cfg.ResolveRunnerTokens()
	if err != nil {
		return err
	}
	if a.cfg.AgentControls.Mode == "enforce" && (a.sqliteStore == nil || !a.sqliteStore.DurableAgentHistory()) {
		return errors.New("tool authorization requires durable file-backed SQLite history with synchronous FULL or EXTRA")
	}
	a.agentRuns, err = a.manager.EnableAgentRuns()
	if err != nil {
		return err
	}
	if a.policyEngine != nil {
		a.agentRuns.TrackPolicy(a.policyEngine)
	}
	if a.sqliteStore != nil {
		a.agentRuns.SetEventSink(a.sqliteStore.AppendAgentEvents)
	}
	if a.cfg.AgentControls.Mode == "enforce" {
		if err = a.agentRuns.EnableToolAuthorization(a.cfg.Approvals.EffectiveTTL()); err != nil {
			return err
		}
	}
	toolPolicy, err := pdp.New(a.cfg.AgentControls.ToolPolicy)
	if err != nil {
		return err
	}
	service := toolauth.Service{Runs: a.agentRuns, Queue: a.approvals, Policy: toolPolicy, ReviewAll: a.cfg.Approvals.Requires(approval.ToolAction)}
	if a.sqliteStore != nil {
		service.Drafts = a.sqliteStore
		service.Clients = make(map[string]string)
		for _, runner := range a.cfg.AgentControls.Runners {
			// Reusing a local writer's identity for discovery must not grant
			// access to its outstanding draft receipts after a restart.
			if runner.MCPCatalog == nil {
				service.Clients[runner.Name] = runner.Client
			}
		}
	}
	a.runnerServer, err = runnerapi.Listen(a.cfg.AgentControls.Socket, service, tokens)
	return err
}

func (a *app) initControlAPI() {
	var controlOpts []control.Option
	if a.agentRuns != nil {
		controlOpts = append(controlOpts, control.WithAgentRuns(a.agentRuns, a.cfg.Control.Auth.OIDC.Issuer, a.cfg.AgentControls.Runners))
	}
	if a.oidc != nil {
		controlOpts = append(controlOpts, control.WithOIDC(a.oidc))
	}
	if a.approvals != nil {
		controlOpts = append(controlOpts, control.WithApprovals(a.cfg.Approvals, a.approvals))
	}
	if a.fleetManager != nil {
		controlOpts = append(controlOpts, control.WithFleetManager(a.fleetManager))
	}
	if a.sqliteStore != nil {
		controlOpts = append(controlOpts, control.WithHistory(a.sqliteStore))
	}
	if a.policyEngine != nil {
		controlOpts = append(controlOpts, control.WithPolicy(a.policyEngine))
	}
	if a.instructionRegistry != nil {
		controlOpts = append(controlOpts, control.WithInstructionRegistry(a.instructionRegistry))
	}
	if a.cfg.Control.Auth.Enabled {
		controlOpts = append(controlOpts, control.WithAuth(a.cfg.Control.Auth.APIKey), control.WithOutcomeReporters(a.cfg.Control.OutcomeReporters))
	}
	// The same redactor that scrubs stored records scrubs flagged content
	// served live. Checked here so a nil *PatternRedactor never becomes a
	// non-nil interface.
	if a.redactor != nil {
		controlOpts = append(controlOpts, control.WithRedactor(a.redactor))
	}
	// Deprecated compatibility shim, deliberately an environment variable and
	// not a config key: it is temporary, it changes nothing at runtime, and it
	// should not grow a home in the settings API. It restores the detector
	// posture block on the unauthenticated /control/health for deployments
	// that scraped it from v0.30.0 or v0.31.0.
	if os.Getenv("ELIDA_CONTROL_HEALTH_LEGACY_DECISION") == "true" {
		controlOpts = append(controlOpts, control.WithLegacyHealthDecision())
		slog.Warn("ELIDA_CONTROL_HEALTH_LEGACY_DECISION is set: the detector posture block is served on the unauthenticated /control/health, which tells any caller that can reach the control port whether anything is enforcing and whether it is working — move those readers to the authenticated /control/decision; this switch will be removed",
			"route", "/control/health",
			"fields", "capability,reason,effective_mode,threshold_set_matches,breaker_open",
		)
	}
	a.controlHandler = control.New(a.store, a.manager, controlOpts...)
	if a.settingsStore != nil {
		a.controlHandler.SetSettingsStore(a.settingsStore)
		a.controlHandler.ApplySavedPolicyRules()
	}
	if a.wsHandler != nil {
		a.controlHandler.SetWebSocketHandler(a.wsHandler)
	}
	if a.cfg.Storage.Enabled {
		a.controlHandler.SetCaptureMode(a.cfg.Storage.CaptureMode)
	}
	if a.fingerprinter != nil {
		a.controlHandler.SetFingerprinter(a.fingerprinter)
	}
	if a.panel != nil {
		a.controlHandler.SetPanel(a.panel)
	}
	// Always wired, so the status reports the configured mode and why the
	// feature is or is not running (disabled, degraded, mode-disabled).
	a.controlHandler.SetDecisionProvider(a)
	a.controlHandler.SetKVEventCounts(a.proxyHandler.KVEventCounts)
	// Always wired, so a settings save applies decision.mode and
	// decision.preprocessing.* and re-caps the runner on a policy.mode
	// change; with no runner it refuses decision changes as not running.
	a.controlHandler.SetDecisionConfigurer(a)

	if a.cfg.Control.Auth.Enabled {
		slog.Info("control API authentication enabled")
	} else {
		slog.Warn("control API authentication is DISABLED — all endpoints are unauthenticated. Set control.auth.enabled=true in production.")
	}
}

func (a *app) startServers() chan error {
	if a.cfg.Control.Enabled {
		a.controlServer = &http.Server{
			Addr:         a.cfg.Control.Listen,
			Handler:      a.controlHandler,
			ReadTimeout:  10 * time.Second,
			WriteTimeout: 10 * time.Second,
			IdleTimeout:  60 * time.Second,
		}
	}

	errChan := make(chan error, 3)

	go func() {
		if a.cfg.TLS.Enabled {
			slog.Info("proxy server starting (HTTPS)", "addr", a.cfg.Listen)
			if err := a.proxyServer.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
				errChan <- fmt.Errorf("proxy server error: %w", err)
			}
		} else {
			slog.Info("proxy server starting (HTTP)", "addr", a.cfg.Listen)
			if err := a.proxyServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				errChan <- fmt.Errorf("proxy server error: %w", err)
			}
		}
	}()

	if a.runnerServer != nil {
		go func() {
			if err := a.runnerServer.Serve(); err != nil {
				errChan <- fmt.Errorf("runner server error: %w", err)
			}
		}()
	}
	if a.controlServer != nil {
		go func() {
			slog.Info("control server starting", "addr", a.cfg.Control.Listen)
			if err := a.controlServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				errChan <- fmt.Errorf("control server error: %w", err)
			}
		}()
	}

	return errChan
}

func (a *app) shutdown(cancel context.CancelFunc) {
	if a.proxyHandler != nil {
		a.proxyHandler.StopKV()
	}
	slog.Info("shutting down gracefully", "timeout", a.cfg.ShutdownTimeout)

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), a.cfg.ShutdownTimeout)
	defer shutdownCancel()
	if a.runnerServer != nil {
		if err := a.runnerServer.Shutdown(shutdownCtx); err != nil {
			slog.Error("runner server shutdown error", "error", err)
		}
	}

	// Step 1: Stop accepting new connections, drain in-flight HTTP requests
	if err := a.proxyServer.Shutdown(shutdownCtx); err != nil {
		slog.Error("proxy server shutdown error", "error", err)
	}

	if a.controlServer != nil {
		a.controlHandler.StopStreams()
		if err := a.controlServer.Shutdown(shutdownCtx); err != nil {
			slog.Error("control server shutdown error", "error", err)
		}
	}

	// Step 1b: No request can start semantic work any more. Drain queued
	// semantic analysis, then close the provider. This runs before the
	// session drain below, so async results still land on their sessions
	// before those sessions are persisted.
	a.shutdownDecision(shutdownCtx)

	// Step 1c: Close the tool lane: refuse new tool batches (a detached
	// async scan can still finish after step 1), let the queued ones land
	// their correlation matches before sessions are persisted below, and
	// stop the workers, all within the lane's own sub-deadline.
	a.shutdownToolLane(shutdownCtx)

	// Step 2: Stop the session manager background loop
	cancel()

	// Step 3: Drain all active sessions (invoke session end callback for each)
	drained := a.manager.DrainActiveSessions()
	if drained > 0 {
		slog.Info("drained sessions on shutdown", "count", drained)
	}

	// Step 4: Close OCSF emitter (flush nozzle connections)
	if a.ocsfEmitter != nil {
		if err := a.ocsfEmitter.Close(); err != nil {
			slog.Error("OCSF emitter close error", "error", err)
		}
	}

	if a.instructionRegistry != nil {
		a.instructionRegistry.Stop()
	}

	// Step 5: Flush telemetry AFTER draining (drain creates new OTEL spans)
	if a.tp != nil {
		if err := a.tp.Shutdown(shutdownCtx); err != nil {
			slog.Error("telemetry shutdown error", "error", err)
		}
	}

	// Step 6: Persist fingerprint baselines
	if a.fingerprinter != nil {
		if err := a.fingerprinter.Close(); err != nil {
			slog.Error("fingerprint close error", "error", err)
		}
	}

	// Step 7: Close storage backends
	if a.redisStore != nil {
		if err := a.redisStore.Close(); err != nil {
			slog.Error("Redis close error", "error", err)
		}
	}

	if a.sqliteStore != nil {
		if err := a.sqliteStore.Close(); err != nil {
			slog.Error("SQLite close error", "error", err)
		}
	}

	slog.Info("ELIDA stopped")
}

// setupTLS configures TLS for the proxy server
func setupTLS(cfg config.TLSConfig) (*tls.Config, error) {
	var cert tls.Certificate
	var err error

	if cfg.AutoCert {
		// Generate self-signed certificate for development
		cert, err = generateSelfSignedCert()
		if err != nil {
			return nil, fmt.Errorf("generating self-signed cert: %w", err)
		}
		slog.Warn("using auto-generated self-signed certificate (development only)")
	} else if cfg.CertFile != "" && cfg.KeyFile != "" {
		// Load certificate from files
		cert, err = tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("loading TLS certificate: %w", err)
		}
		slog.Info("loaded TLS certificate", "cert", cfg.CertFile, "key", cfg.KeyFile)
	} else {
		return nil, fmt.Errorf("TLS enabled but no certificate configured (set cert_file/key_file or auto_cert)")
	}

	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// generateSelfSignedCert creates a self-signed certificate for development
func generateSelfSignedCert() (tls.Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}

	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			Organization: []string{"ELIDA Development"},
			CommonName:   "localhost",
		},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost", "elida", "*.elida.local"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})

	privBytes, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: privBytes})

	return tls.X509KeyPair(certPEM, keyPEM)
}

// printValidationResult prints a human-readable validation result
func printValidationResult(configPath string, result *config.ValidationResult) {
	if result.Valid {
		fmt.Printf("✓ Configuration valid: %s\n", configPath)
		fmt.Printf("  Listen: %s\n", result.Summary.Listen)
		if result.Summary.BackendCount > 0 {
			fmt.Printf("  Backends: %d configured (default: %s)\n", result.Summary.BackendCount, result.Summary.DefaultBackend)
		}
		if result.Summary.PolicyEnabled {
			if result.Summary.PolicyPreset != "" {
				fmt.Printf("  Policy: enabled (preset: %s)\n", result.Summary.PolicyPreset)
			} else {
				fmt.Printf("  Policy: enabled (%d rules)\n", result.Summary.PolicyRules)
			}
		} else {
			fmt.Printf("  Policy: disabled\n")
		}
		if result.Summary.StorageEnabled {
			fmt.Printf("  Storage: enabled (capture_mode: %s)\n", result.Summary.CaptureMode)
		} else {
			fmt.Printf("  Storage: disabled\n")
		}
		if result.Summary.TLSEnabled {
			fmt.Printf("  TLS: enabled\n")
		}
		if result.Summary.WebSocketEnabled {
			fmt.Printf("  WebSocket: enabled\n")
		}
	} else {
		fmt.Fprintf(os.Stderr, "✗ Configuration invalid: %s\n", configPath)
		for _, e := range result.Errors {
			if e.Hint != "" {
				fmt.Fprintf(os.Stderr, "  - %s: %s\n    hint: %s\n", e.Field, e.Message, e.Hint)
			} else {
				fmt.Fprintf(os.Stderr, "  - %s: %s\n", e.Field, e.Message)
			}
		}
	}
	for _, w := range result.Warnings {
		if w.Hint != "" {
			fmt.Fprintf(os.Stderr, "  ⚠ %s: %s\n    hint: %s\n", w.Field, w.Message, w.Hint)
		} else {
			fmt.Fprintf(os.Stderr, "  ⚠ %s: %s\n", w.Field, w.Message)
		}
	}
}
