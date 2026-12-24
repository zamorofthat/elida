package session

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// v0.36.0 gave every record an ordinary session TTL. Repair before
// serving: a blocked ID might not be requested until after that TTL.
// Scan the literal namespace because the old SET and SADD were separate.
func (s *RedisStore) repairKillTTLs(ctx context.Context) error {
	const batchSize = 64
	escape := strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`, "]", `\]`)
	pattern := escape.Replace(s.keyPrefix) + "*"
	var cursor uint64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		keys, next, err := s.client.Scan(ctx, cursor, pattern, batchSize).Result()
		if err != nil {
			return err
		}
		keys = slices.DeleteFunc(keys, func(key string) bool { return key == s.indexKey() })
		// COUNT is a hint. Bound the number of documents held at once.
		for batch := range slices.Chunk(keys, batchSize) {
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
		if json.Unmarshal(raw, &d) != nil || d.State < Active || d.State > TimedOut || s.sessionKey(d.ID) != key {
			return errors.New("invalid Redis session document")
		}
		if d.State != Killed || ttl < 0 {
			continue
		}
		if until := d.killDeadline(); until == nil {
			writes.Persist(ctx, key)
		} else {
			// Never restart a duration or shorten normal retention.
			remaining := remainingBlockTTL(*until, time.Now())
			if remaining <= ttl {
				continue
			}
			writes.PExpire(ctx, key, remaining)
		}
		writes.SAdd(ctx, s.indexKey(), d.ID)
	}
	if writes.Len() == 0 {
		return nil
	}
	_, err := writes.Exec(ctx)
	return err
}
