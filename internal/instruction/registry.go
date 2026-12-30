package instruction

import (
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Redactor redacts sensitive content before persistence.
type Redactor interface {
	Redact(content string) string
}

// Store is the storage interface the registry needs.
type Store interface {
	GetInstructionFile(hash string) (*Record, error)
	SaveInstructionFile(record Record) error
	IncrementInstructionFileSessionCount(hash string, lastSeen time.Time) error
	SaveEvent(evt Event) error
	// SavePathVersion upserts on (source_path, hash). It never moves
	// first_seen, never lowers caused from true to false, only advances
	// last_seen, and keeps prev_hash, change_type and the diff as first written.
	SavePathVersion(v PathVersion) error
	// ListPathVersions returns at most limit versions, newest last_seen first.
	ListPathVersions(limit int) ([]PathVersion, error)
}

// PathVersion is one version of one named instruction file, as seen by any
// session. It holds hashes, counts, rule and tool names and times; never file
// text, tool arguments or line hashes.
type PathVersion struct {
	SourcePath, Hash, PrevHash string
	FirstSeen, LastSeen        time.Time
	ChangeType                 string // "first_seen", "in_session", "since_last_seen"
	Caused                     bool
	CauseTool                  string
	DiffKnown                  bool
	LinesAdded, LinesRemoved   int
	AddedRuleHits              []string
}

// Version change types, as stored in PathVersion.ChangeType.
const (
	VersionFirstSeen     = "first_seen"
	VersionInSession     = string(ChangeInSession)
	VersionSinceLastSeen = string(ChangeSinceLastSeen)
)

const (
	// MaxLoadedPathVersions bounds the rows LoadPathVersions reads.
	MaxLoadedPathVersions = 50000
	// PathVersionTouchInterval is how far a version's last_seen must move
	// past its last written value before the row is written again.
	PathVersionTouchInterval = 5 * time.Minute
)

// Event represents an instruction integrity event for the events table.
type Event struct {
	Timestamp time.Time
	EventType string
	SessionID string
	Severity  string
	Data      map[string]interface{}
}

// registryEntry tracks the status of a known instruction file hash.
// scanResult is stored uncapped: entries are keyed by content hash alone, and
// the same bytes can arrive at either confidence.
type registryEntry struct {
	status     ScanStatus
	scanResult ScanResult
	stored     atomic.Bool // true only after the worker has seen or saved the row
}

// jobKind says what an asyncJob asks the worker to write.
type jobKind int

const (
	jobInstructionFile jobKind = iota // register a file or count another observation
	jobPathVersion                    // upsert a version row (Observe)
	jobEvent                          // save a change event (Observe)
)

// asyncJob is sent to the background worker for persistence.
type asyncJob struct {
	kind      jobKind
	sessionID string
	file      InstructionFile
	entry     *registryEntry
	version   PathVersion
	event     Event
}

// Registry is the in-memory hash registry with inline scanning and async persistence.
type Registry struct {
	scanner        *Scanner
	store          Store
	redactor       Redactor
	tracker        *Tracker
	privateTracker *Tracker

	mu           sync.RWMutex
	entries      map[string]*registryEntry
	metadataOnly func(string) bool

	fileJobs      chan asyncJob
	historyJobs   chan asyncJob
	done          chan struct{}
	stopOnce      sync.Once
	droppedJobs   atomic.Int64
	storageErrors atomic.Int64

	// Senders hold a read lock until enqueue returns. Stop holds the
	// write lock while closing both queues.
	sendMu sync.RWMutex
	closed bool
}

// NewRegistry creates a registry with the given scanner, storage backend, and async queue size.
func NewRegistry(scanner *Scanner, store Store, queueSize int) *Registry {
	if queueSize <= 0 {
		queueSize = 100
	}
	r := &Registry{
		scanner:        scanner,
		store:          store,
		tracker:        newTracker(scanner),
		privateTracker: newTracker(scanner),
		entries:        make(map[string]*registryEntry),
		fileJobs:       make(chan asyncJob, queueSize),
		historyJobs:    make(chan asyncJob, queueSize),
		done:           make(chan struct{}),
	}
	go r.worker()
	return r
}

// SetMetadataOnlySessions installs a pure session classifier at startup.
// Private changes must never become the baseline for a public path history.
func (r *Registry) SetMetadataOnlySessions(match func(string) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metadataOnly = match
}

func (r *Registry) isPrivate(sessionID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.metadataOnly != nil && r.metadataOnly(sessionID)
}

// SetRedactor sets the redactor for content persistence.
func (r *Registry) SetRedactor(red Redactor) {
	r.mu.Lock()
	r.redactor = red
	r.mu.Unlock()
}

// Stop shuts down the async worker.
// It is safe to call more than once.
func (r *Registry) Stop() {
	r.stopOnce.Do(func() {
		r.sendMu.Lock()
		r.closed = true
		close(r.fileJobs)
		close(r.historyJobs)
		r.sendMu.Unlock()
	})
	<-r.done
}

// enqueue hands job to the worker without blocking; a full queue drops it.
// After Stop it drops the job.
func (r *Registry) enqueue(job asyncJob, hash string) {
	r.sendMu.RLock()
	defer r.sendMu.RUnlock()
	if r.closed {
		r.droppedJobs.Add(1)
		return
	}
	// The proxy checks every file before submitting version and change
	// evidence. A batch of cache hits must leave room for that evidence.
	queue := r.historyJobs
	if job.kind == jobInstructionFile {
		queue = r.fileJobs
	}
	select {
	case queue <- job:
	default:
		r.droppedJobs.Add(1)
		slog.Warn("instruction async queue full, dropping job", "hash", truncHash(hash))
	}
}

// truncHash returns the first 16 characters of a hash, or the full hash if shorter.
func truncHash(hash string) string {
	if len(hash) > 16 {
		return hash[:16]
	}
	return hash
}

// Check evaluates an instruction file: cache hit → fast return, miss → inline scan + async queue.
func (r *Registry) Check(sessionID string, file *InstructionFile) ScanResult {
	if file == nil {
		return ScanResult{}
	}

	// The shared cache holds matched text and updates persistent file counts
	// even on a hit. Private files bypass it in both directions.
	if r.isPrivate(sessionID) {
		result := r.scan(file)
		for i := range result.Violations {
			result.Violations[i].MatchedText = ""
		}
		return result.CappedFor(file.Confidence)
	}

	// Fast path: known hash
	r.mu.RLock()
	entry, ok := r.entries[file.Hash]
	r.mu.RUnlock()

	if ok {
		r.queueFile(sessionID, file, entry)
		slog.Debug("instruction file cache hit",
			"session_id", sessionID, "hash", truncHash(file.Hash), "status", entry.status)
		return entry.scanResult.CappedFor(file.Confidence)
	}

	// Cache miss: inline scan
	result := r.scan(file)

	status := ScanStatusClean
	if len(result.Violations) > 0 {
		status = ScanStatusFlagged
	}

	entry = &registryEntry{status: status, scanResult: result}
	r.mu.Lock()
	r.entries[file.Hash] = entry
	r.mu.Unlock()

	slog.Info("instruction file registered",
		"session_id", sessionID,
		"hash", truncHash(file.Hash),
		"type", file.Type.String(),
		"confidence", file.Confidence,
		"status", status,
		"violations", len(result.Violations),
	)

	r.queueFile(sessionID, file, entry)

	return result.CappedFor(file.Confidence)
}

func (r *Registry) scan(file *InstructionFile) ScanResult {
	if r.scanner == nil {
		return ScanResult{}
	}
	return r.scanner.Scan(file.Content)
}

// queueFile orders hits behind registration. Until the row exists, a later
// observation can retry a dropped or failed registration using its own file.
func (r *Registry) queueFile(sessionID string, file *InstructionFile, entry *registryEntry) {
	if r.store == nil {
		return
	}
	job := asyncJob{kind: jobInstructionFile, entry: entry}
	if entry.stored.Load() {
		job.file.Hash = file.Hash
	} else {
		job.file = *file
		job.sessionID = sessionID
	}
	r.enqueue(job, file.Hash)
}

// One writer keeps each queue in order and drains both on shutdown.
func (r *Registry) worker() {
	defer close(r.done)
	files, history := r.fileJobs, r.historyJobs
	for files != nil || history != nil {
		select {
		case job, ok := <-files:
			if !ok {
				files = nil
				continue
			}
			r.processJob(job)
		case job, ok := <-history:
			if !ok {
				history = nil
				continue
			}
			r.processJob(job)
		}
	}
}

func (r *Registry) storeFailed(operation string, err error) bool {
	if err == nil {
		return false
	}
	r.storageErrors.Add(1)
	// Store errors can quote private paths or instruction text. Keep the
	// operation and error type for diagnosis without logging the message.
	slog.Error("instruction history storage failure", "operation", operation, "error_type", fmt.Sprintf("%T", err))
	return true
}

func (r *Registry) processJob(job asyncJob) {
	switch job.kind {
	case jobPathVersion:
		r.storeFailed("save_version", r.store.SavePathVersion(job.version))
		return
	case jobEvent:
		r.storeFailed("save_change", r.store.SaveEvent(job.event))
		return
	}

	now := time.Now()
	file := job.file
	if !job.entry.stored.Load() {
		existing, err := r.store.GetInstructionFile(file.Hash)
		// SQLite replaces on save. A failed lookup cannot establish absence.
		if r.storeFailed("lookup_file", err) {
			return
		}
		if existing == nil {
			r.registerFile(job, now)
			return
		}
		job.entry.stored.Store(true)
	}
	r.storeFailed("increment_count", r.store.IncrementInstructionFileSessionCount(file.Hash, now))
}

func (r *Registry) registerFile(job asyncJob, now time.Time) {
	file := job.file
	status := string(job.entry.status)
	r.mu.RLock()
	red := r.redactor
	r.mu.RUnlock()

	content := file.Content
	if red != nil {
		content = red.Redact(content)
	}

	record := Record{
		Hash:         file.Hash,
		FileType:     file.Type.String(),
		Confidence:   string(file.Confidence),
		SourcePath:   file.SourcePath,
		Content:      content,
		ScanStatus:   status,
		ScanResults:  job.entry.scanResult.Violations,
		FirstSeen:    now,
		LastSeen:     now,
		SessionCount: 1,
	}

	if r.storeFailed("save_file", r.store.SaveInstructionFile(record)) {
		return
	}
	job.entry.stored.Store(true)

	// A medium-confidence file was picked out by a heuristic, so its
	// ordinary rule hits are recorded without raising an alarm.
	severity := "info"
	if status == string(ScanStatusFlagged) &&
		(file.Confidence != ConfidenceMedium || job.entry.scanResult.hasHiddenContent()) {
		severity = "critical"
	}
	r.storeFailed("save_first_seen", r.store.SaveEvent(Event{
		Timestamp: now,
		EventType: "instruction_integrity",
		SessionID: job.sessionID,
		Severity:  severity,
		Data: map[string]interface{}{
			"hash":        file.Hash,
			"file_type":   file.Type.String(),
			"change_type": "first_seen",
			"status":      status,
			"violations":  len(job.entry.scanResult.Violations),
		},
	}))
}
