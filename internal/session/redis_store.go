package session

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"
)

// RedisConfig holds Redis connection configuration
type RedisConfig struct {
	Addr             string        `yaml:"addr"`
	Password         string        `yaml:"password"`
	DB               int           `yaml:"db"`
	KeyPrefix        string        `yaml:"key_prefix"`
	MigrationTimeout time.Duration `yaml:"migration_timeout"`
}

// Local requests and Redis notifications can observe the same kill.
// All copies of a session share a single idempotent close operation.
type redisKillSignal struct {
	done    chan struct{}
	stop    func()
	start   time.Time
	resumes uint64
}

func newRedisKillSignal(start time.Time, resumes uint64) *redisKillSignal {
	ch := make(chan struct{})
	return &redisKillSignal{
		done:    ch,
		stop:    sync.OnceFunc(func() { close(ch) }),
		start:   start,
		resumes: resumes,
	}
}

// RedisStore implements Store interface using Redis
type RedisStore struct {
	client    *redis.Client
	keyPrefix string
	ttl       time.Duration

	// Local cache of kill channels (can't store channels in Redis)
	mu        sync.RWMutex
	killChans map[string]*redisKillSignal

	// Pub/sub for kill signals across instances
	pubsub    *redis.PubSub
	killTopic string
}

// NewRedisStore creates a new Redis-backed session store
func NewRedisStore(cfg RedisConfig, sessionTTL time.Duration) (*RedisStore, error) {
	if cfg.MigrationTimeout < 0 {
		return nil, fmt.Errorf("invalid negative Redis migration timeout")
	}
	client := redis.NewClient(&redis.Options{
		Addr:     cfg.Addr,
		Password: cfg.Password,
		DB:       cfg.DB,
	})

	// Test connection
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("failed to connect to Redis: %w", err)
	}

	keyPrefix := cfg.KeyPrefix
	if keyPrefix == "" {
		keyPrefix = "elida:session:"
	}

	store := &RedisStore{
		client:    client,
		keyPrefix: keyPrefix,
		ttl:       sessionTTL + 5*time.Minute, // Keep slightly longer than session timeout
		killChans: make(map[string]*redisKillSignal),
		// Redis Pub/Sub ignores SELECT. Encode the prefix literally so that
		// even prefixes with ACL glob characters have an exact channel.
		killTopic: fmt.Sprintf("elida:kill:v2:%d:%x", cfg.DB, keyPrefix),
	}

	budget := cmp.Or(cfg.MigrationTimeout, 5*time.Minute)
	repairCtx, stopRepair := context.WithTimeout(context.Background(), budget)
	err := store.migrateKillTTLs(repairCtx)
	stopRepair()
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("repair Redis kill retention: %w", err)
	}

	subCtx, stopSubscribe := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopSubscribe()
	store.pubsub = client.Subscribe(subCtx, store.killTopic)
	// Subscribe returns before Redis confirms the subscription. Close the
	// startup window in which the first kill can reach no listeners.
	if _, err := store.pubsub.ReceiveTimeout(subCtx, 5*time.Second); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("subscribe to Redis kill notifications: %w", err)
	}

	// Start listening for kill signals in background
	go store.listenForKillSignals()

	slog.Info("Redis store initialized",
		"addr", cfg.Addr,
		"key_prefix", keyPrefix,
	)

	return store, nil
}

// sessionKey returns the Redis key for a session
func (s *RedisStore) sessionKey(id string) string {
	return s.keyPrefix + id
}

// indexKey returns the Redis key for the session index
func (s *RedisStore) indexKey() string {
	return s.keyPrefix + "_index"
}

// Get retrieves a session by ID
func (s *RedisStore) Get(id string) (*Session, bool) {
	sess, err := s.GetContext(context.Background(), id)
	if err != nil {
		slog.Error("Redis Get error", "session_id", id, "error", err)
	}
	return sess, sess != nil
}

// Older writers used the raw header as the Redis key, but encoding/json
// replaced each invalid UTF-8 byte in the stored ID with U+FFFD.
func matchesStoredID(id, stored string) bool {
	return id == stored || (!utf8.ValidString(id) && string([]rune(id)) == stored)
}

// GetContext distinguishes a missing session from a failed read for callers
// that need to verify the absence of a live session.
func (s *RedisStore) GetContext(ctx context.Context, id string) (*Session, error) {
	data, err := s.client.Get(ctx, s.sessionKey(id)).Bytes()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sd, err := decodeRedisSession(id, data)
	if err != nil {
		return nil, err
	}
	return s.sessionFromData(sd), nil
}

// Reads and WATCH retries must use the original key, even when JSON
// replaced invalid bytes in a legacy ID.
func decodeRedisSession(id string, data []byte) (*sessionData, error) {
	var sd *sessionData
	if err := json.Unmarshal(data, &sd); err != nil {
		return nil, err
	}
	if sd == nil || !matchesStoredID(id, sd.ID) {
		return nil, fmt.Errorf("stored Redis session ID does not match key")
	}
	sd.ID = id
	return sd, nil
}

// Put stores a session
func (s *RedisStore) Put(session *Session) {
	saveCopy(s, session, false)
}

// A killed session is the block itself. Choose expiry from the merged
// record, including on a late request save from another replica.
func (s *RedisStore) ttlFor(sd *sessionData, now time.Time) time.Duration {
	if sd.State != Killed {
		return s.ttl
	}
	until := sd.killDeadline()
	if until == nil {
		// Redis SET with zero expiration persists the key. For legacy kills
		// without an explicit mode, leave expiry to manager cleanup.
		return 0
	}
	return max(s.ttl, remainingBlockTTL(*until, now))
}

func (sd *sessionData) killDeadline() *time.Time {
	if sd.EndTime == nil {
		return nil
	}
	kb := KillBlockConfig{Mode: sd.KillBlockMode, Duration: sd.KillBlockDuration}
	return kb.deadline(*sd.EndTime)
}

func remainingBlockTTL(until, now time.Time) time.Duration {
	// Redis truncates sub-millisecond expiry. Never round a block down.
	return until.Add(time.Millisecond - time.Nanosecond).Sub(now).Truncate(time.Millisecond)
}

// WATCH guards the whole read/merge/write, including across ELIDA replicas.
func (s *RedisStore) update(id string, fn func(*sessionData) *sessionData) error {
	if id == killMigrationID || id == "_index" {
		return fmt.Errorf("invalid Redis session ID")
	}
	ctx := context.Background()
	key := s.sessionKey(id)
	for attempt := range 32 {
		err := s.client.Watch(ctx, func(tx *redis.Tx) error {
			raw, err := tx.Get(ctx, key).Bytes()
			var cur *sessionData
			if err == nil {
				cur, err = decodeRedisSession(id, raw)
				if err != nil {
					return err
				}
			} else if err != redis.Nil {
				return err
			}
			next := fn(cur)
			if next == nil {
				return nil
			}
			// A legacy ID can finish its existing lifetime, but may never
			// create a session or start a new lifetime under the same key.
			sameLifetime := cur != nil && cur.StartTime.Equal(next.StartTime)
			if next.ID != id || (!sameLifetime && !utf8.ValidString(id)) {
				return fmt.Errorf("invalid Redis session ID")
			}
			if sameLifetime {
				next.ResumeCount = cur.ResumeCount
				if cur.State == Killed && next.State == Active {
					next.ResumeCount++
				}
			}
			data, err := json.Marshal(next)
			if err != nil {
				return err
			}
			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.Set(ctx, key, data, s.ttlFor(next, time.Now()))
				pipe.SAdd(ctx, s.indexKey(), id)
				return nil
			})
			return err
		}, key)
		if err == redis.TxFailedErr {
			time.Sleep(time.Duration(attempt+1) * time.Millisecond)
			continue
		}
		if err != nil {
			return err
		}
		return nil
	}
	return redis.TxFailedErr
}

var _ dataPutter = (*RedisStore)(nil)

// Delete removes a session
func (s *RedisStore) Delete(id string) {
	ctx := context.Background()

	if err := s.client.Del(ctx, s.sessionKey(id)).Err(); err != nil {
		slog.Error("Redis Del error", "session_id", id, "error", err)
	}

	if err := s.client.SRem(ctx, s.indexKey(), id).Err(); err != nil {
		slog.Error("Redis SRem error", "session_id", id, "error", err)
	}

	// Clean up local kill channel
	s.mu.Lock()
	if signal := s.killChans[id]; signal != nil {
		signal.stop()
		delete(s.killChans, id)
	}
	s.mu.Unlock()
}

// List returns all sessions matching the filter
func (s *RedisStore) List(filter func(*Session) bool) []*Session {
	ctx := context.Background()

	// Get all session IDs from index
	ids, err := s.client.SMembers(ctx, s.indexKey()).Result()
	if err != nil {
		slog.Error("Redis SMembers error", "error", err)
		return nil
	}

	var result []*Session
	for _, id := range ids {
		sess, err := s.GetContext(ctx, id)
		if err != nil {
			slog.Error("Redis session lookup failed", "session_id", id, "error", err)
			continue
		}
		if sess == nil {
			// Session expired, remove from index
			s.client.SRem(ctx, s.indexKey(), id)
			continue
		}

		if filter == nil || filter(sess) {
			result = append(result, sess)
		}
	}

	return result
}

// Count returns the number of sessions matching the filter
func (s *RedisStore) Count(filter func(*Session) bool) int {
	sessions := s.List(filter)
	return len(sessions)
}

type redisKillNotice struct {
	ID       string    `json:"id,omitempty"`
	LegacyID []byte    `json:"legacy_id,omitempty"`
	Start    time.Time `json:"start_time"`
	Resumes  *uint64   `json:"resume_count"`
}

// PublishKill uses the committed copy. Looking up the ID again could target
// a new session or a resume that raced with publication.
func (s *RedisStore) PublishKill(sess *Session) error {
	resumes := sess.lifecycleState().ResumeCount
	notice := redisKillNotice{ID: sess.ID, Start: sess.StartTime, Resumes: &resumes}
	// JSON strings replace invalid UTF-8. Preserve legacy keys byte for byte.
	if !utf8.ValidString(notice.ID) {
		notice.LegacyID, notice.ID = []byte(notice.ID), ""
	}
	payload, err := json.Marshal(notice)
	if err != nil {
		return err
	}
	subscribers, err := s.client.Publish(context.Background(), s.killTopic, payload).Result()
	if err != nil {
		return err
	}
	if subscribers == 0 {
		return fmt.Errorf("kill notification had no Redis subscribers")
	}
	return nil
}

// listenForKillSignals listens for kill signals from other instances
func (s *RedisStore) listenForKillSignals() {
	// Redis Pub/Sub has no replay. The initial SUBSCRIBE was consumed at
	// startup, so every subsequent acknowledgement closes a possible gap.
	// Coalesce reconnects and keep receiving kills during the scan.
	recheck := make(chan struct{}, 1)
	defer close(recheck)
	go func() {
		for range recheck {
			s.recheckKillSignals()
		}
	}()

	for event := range s.pubsub.ChannelWithSubscriptions() {
		if sub, ok := event.(*redis.Subscription); ok {
			if sub.Kind == "subscribe" && sub.Channel == s.killTopic {
				select {
				case recheck <- struct{}{}:
				default:
				}
			}
			continue
		}
		msg, ok := event.(*redis.Message)
		if !ok || msg.Channel != s.killTopic {
			continue
		}
		var notice redisKillNotice
		if json.Unmarshal([]byte(msg.Payload), &notice) != nil || notice.Start.IsZero() || notice.Resumes == nil {
			continue
		}
		id := notice.ID
		if len(notice.LegacyID) != 0 {
			if id != "" || utf8.Valid(notice.LegacyID) {
				continue
			}
			id = string(notice.LegacyID)
		}
		if id == "" {
			continue
		}
		s.mu.RLock()
		signal := s.killChans[id]
		// A replica may have missed an earlier kill. Stop older requests
		// from this lifetime too, but never a subsequent resume.
		if signal != nil && signal.start.Equal(notice.Start) && signal.resumes <= *notice.Resumes {
			signal.stop()
		}
		s.mu.RUnlock()
	}
}

// Revalidate the exact local signals that could have missed a notification.
// A kill followed by a resume must stop the old requests even though Redis
// now says Active. Never hold the map lock across network operations.
func (s *RedisStore) recheckKillSignals() {
	type pending struct {
		id     string
		signal *redisKillSignal
		cmd    *redis.StringCmd
	}
	s.mu.RLock()
	var checks []pending
	for id, signal := range s.killChans {
		select {
		case <-signal.done:
		default:
			checks = append(checks, pending{id: id, signal: signal})
		}
	}
	s.mu.RUnlock()

	ctx := context.Background()
	for batch := range slices.Chunk(checks, 64) {
		pipe := s.client.Pipeline()
		for i := range batch {
			batch[i].cmd = pipe.Get(ctx, s.sessionKey(batch[i].id))
		}
		// One missing key can fail Exec. Inspect each result independently.
		_, _ = pipe.Exec(ctx)
		for _, check := range batch {
			raw, err := check.cmd.Bytes()
			var cur struct {
				ID      string    `json:"id"`
				State   *State    `json:"state"`
				Start   time.Time `json:"start_time"`
				Resumes uint64    `json:"resume_count"`
			}
			valid := err == nil && json.Unmarshal(raw, &cur) == nil && cur.ID == check.id && cur.State != nil && !cur.Start.IsZero()
			s.mu.Lock()
			signal := check.signal
			if s.killChans[check.id] == signal {
				if !valid {
					// Fail closed for existing work. A later successful read
					// can establish a fresh listener for a healthy session.
					signal.stop()
					delete(s.killChans, check.id)
				} else if *cur.State != Active || signal.resumes != cur.Resumes ||
					(!signal.start.IsZero() && !signal.start.Equal(cur.Start)) {
					signal.stop()
				}
			}
			s.mu.Unlock()
		}
		// Release the wire records before fetching the next batch.
		clear(batch)
	}
}

// GetKillChan registers a local listener. The first session load binds
// it to a lifetime before it can receive remote notifications.
func (s *RedisStore) GetKillChan(id string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.killChans[id] == nil {
		s.killChans[id] = newRedisKillSignal(time.Time{}, 0)
	}
	return s.killChans[id].done
}

// Close closes the Redis connection
func (s *RedisStore) Close() error {
	if s.pubsub != nil {
		_ = s.pubsub.Close()
	}
	return s.client.Close()
}

// sessionFromData converts Redis data to a Session wired to the store's
// local kill channel for the session.
func (s *RedisStore) sessionFromData(sd *sessionData) *Session {
	s.mu.Lock()
	signal := s.killChans[sd.ID]
	if signal != nil {
		// GetKillChan may have registered a listener before the first read.
		if signal.start.IsZero() {
			signal.start = sd.StartTime
		}
		order := sd.StartTime.Compare(signal.start)
		if order == 0 {
			order = cmp.Compare(sd.ResumeCount, signal.resumes)
		}
		switch order {
		case -1:
			// An out-of-order GET from an older lifetime cannot join or
			// cancel the current requests.
			s.mu.Unlock()
			ch := make(chan struct{})
			close(ch)
			return newSessionFromData(sd, ch)
		case 1:
			signal.stop()
			signal = nil
		}
	}
	if signal == nil {
		signal = newRedisKillSignal(sd.StartTime, sd.ResumeCount)
		s.killChans[sd.ID] = signal
	}
	if sd.State == Killed {
		signal.stop()
	}
	s.mu.Unlock()

	session := newSessionFromData(sd, signal.done)
	session.stopKill = signal.stop
	return session
}

// UpdateSession updates a session in Redis (call after modifying session)
func (s *RedisStore) UpdateSession(sess *Session) {
	s.Put(sess)
}
