package session

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// NUL cannot occur in an HTTP header. Keep the versioned marker with its
// namespace so clearing or restoring an old database also resets migration.
const (
	killMigrationID    = "\x00kill-ttl:v1"
	killMigrationLease = 30 * time.Second
	killMigrationDone  = "done"
)

// A single replica scans while peers wait for a durable completion marker.
// An abandoned lease expires. Neither an incomplete scan nor an expired
// owner can publish success.
func (s *RedisStore) migrateKillTTLs(ctx context.Context) error {
	key := s.sessionKey(killMigrationID)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		state, err := s.client.Get(ctx, key).Result()
		switch {
		case err == redis.Nil:
			owner := uuid.NewString()
			claimed, claimErr := s.client.SetNX(ctx, key, owner, killMigrationLease).Result()
			if claimErr != nil {
				return claimErr
			}
			if !claimed {
				continue // Another replica won the race. Read its state.
			}
			if repairErr := s.repairKillTTLs(ctx, owner); repairErr != nil {
				// Allow immediate retry. If Redis is down the lease expires.
				cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = s.updateKillMigration(cleanup, owner, "")
				return repairErr
			}
			return s.updateKillMigration(ctx, owner, killMigrationDone)
		case err != nil:
			return err
		case state == killMigrationDone:
			return nil
		case uuid.Validate(state) != nil:
			return errors.New("invalid Redis kill migration marker")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Compare the lease under WATCH before renewing, releasing or completing it.
func (s *RedisStore) updateKillMigration(ctx context.Context, owner, next string) error {
	key := s.sessionKey(killMigrationID)
	return s.client.Watch(ctx, func(tx *redis.Tx) error {
		current, err := tx.Get(ctx, key).Result()
		if err != nil {
			return err
		}
		if current != owner {
			return errors.New("lost Redis kill migration lease")
		}
		_, err = tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
			switch next {
			case "":
				p.Del(ctx, key)
			case killMigrationDone:
				p.Set(ctx, key, killMigrationDone, 0)
			case owner:
				p.PExpire(ctx, key, killMigrationLease)
			default:
				return errors.New("invalid Redis migration lease transition")
			}
			return nil
		})
		return err
	}, key)
}

// v0.36.0 gave every record an ordinary session TTL. Repair before
// serving: a blocked ID might not be requested until after that TTL.
// Scan the literal namespace because the old SET and SADD were separate.
func (s *RedisStore) repairKillTTLs(ctx context.Context, owner string) error {
	// SCAN counts database keys, even when almost none match the prefix.
	// A larger hint reduces round trips without growing the document batch.
	const scanCount, batchSize = 1024, 64
	renewAt := time.Now().Add(killMigrationLease / 3)
	escape := strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`, "]", `\]`)
	pattern := escape.Replace(s.keyPrefix) + "*"
	renew := func() error {
		if time.Now().Before(renewAt) {
			return nil
		}
		renewAt = time.Now().Add(killMigrationLease / 3)
		return s.updateKillMigration(ctx, owner, owner)
	}
	var cursor uint64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := renew(); err != nil {
			return err
		}
		keys, next, err := s.client.Scan(ctx, cursor, pattern, scanCount).Result()
		if err != nil {
			return err
		}
		keys = slices.DeleteFunc(keys, func(key string) bool {
			return key == s.indexKey() || key == s.sessionKey(killMigrationID)
		})
		// COUNT is a hint. Bound the number of documents held at once.
		for batch := range slices.Chunk(keys, batchSize) {
			if err := renew(); err != nil {
				return err
			}
			if err := s.repairKillBatch(ctx, batch); err != nil {
				return err
			}
		}
		if next == 0 {
			return ctx.Err()
		}
		cursor = next
	}
}

// WATCH through EXEC so a racing resume or replacement never inherits
// the old kill's expiry. A conflict re-reads the current records.
func (s *RedisStore) repairKillBatch(ctx context.Context, keys []string) error {
	for range 32 {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := s.client.Watch(ctx, func(tx *redis.Tx) error {
			return s.repairWatchedKills(ctx, tx, keys)
		}, keys...)
		if err != redis.TxFailedErr {
			return err
		}
	}
	return redis.TxFailedErr
}

func (s *RedisStore) repairWatchedKills(ctx context.Context, tx *redis.Tx, keys []string) error {
	pipe := tx.Pipeline()
	docs := make([]*redis.StringCmd, len(keys))
	ttls := make([]*redis.DurationCmd, len(keys))
	for i, key := range keys {
		docs[i] = pipe.Get(ctx, key)
		ttls[i] = pipe.PTTL(ctx, key)
	}
	// A key can disappear between SCAN and GET. Check each reply.
	// Compare PTTL against a deadline measured no later than Redis's
	// sample. Reply latency and decoding must never hide a shortfall.
	sampledAt := time.Now()
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return err
	}
	writes := tx.TxPipeline()
	for i, key := range keys {
		ttl, err := ttls[i].Result()
		if err != nil {
			return err
		}
		raw, err := docs[i].Bytes()
		if err == redis.Nil {
			continue
		}
		if err != nil {
			return err
		}
		d := sessionData{State: -1}
		id := strings.TrimPrefix(key, s.keyPrefix)
		if json.Unmarshal(raw, &d) != nil || d.State < Active || d.State > TimedOut || !matchesStoredID(id, d.ID) {
			return errors.New("invalid Redis session document")
		}
		if d.State != Killed || ttl == -2 { // disappeared before PTTL
			continue
		}
		// EXEC may have applied PERSIST/PEXPIRE even if SADD failed.
		// Rebuild membership on retry, including already persistent kills.
		writes.SAdd(ctx, s.indexKey(), id)
		if ttl == -1 { // already persistent
			continue
		}
		if until := d.killDeadline(); until == nil {
			writes.Persist(ctx, key)
		} else {
			// Never restart a duration or shorten normal retention.
			remaining := remainingBlockTTL(*until, sampledAt)
			if remaining <= ttl {
				continue
			}
			writes.PExpire(ctx, key, remaining)
		}
	}
	if writes.Len() == 0 {
		return nil
	}
	_, err := writes.Exec(ctx)
	return err
}
