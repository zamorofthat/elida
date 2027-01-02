//go:build kv_events

package proxy

import (
	"bytes"
	"context"
	"encoding/binary"
	"time"

	"github.com/go-zeromq/zmq4"
	"github.com/vmihailenco/msgpack/v5"
)

func (k *kvRouter) startEvents() error {
	ctx, cancel := context.WithCancel(context.Background())
	k.stop = cancel
	for name, endpoint := range k.cfg.Events.Endpoints {
		go func() {
			for ctx.Err() == nil {
				k.subscribe(ctx, name, endpoint)
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
			}
		}()
	}
	return nil
}
func (k *kvRouter) subscribe(ctx context.Context, name, endpoint string) {
	sub := zmq4.NewSub(ctx, zmq4.WithDialerTimeout(2*time.Second), zmq4.WithDialerMaxRetries(1), zmq4.WithAutomaticReconnect(true))
	defer func() { _ = sub.Close() }()
	if sub.Dial(endpoint) != nil || sub.SetOption(zmq4.OptionSubscribe, k.cfg.Events.Topic) != nil {
		return
	}
	var feed kvFeed
	for ctx.Err() == nil {
		msg, err := sub.Recv()
		if err != nil {
			return
		}
		if len(msg.Frames) == 3 && string(msg.Frames[0]) == k.cfg.Events.Topic {
			feed.apply(k, name, msg.Frames, k.cfg.Events.StaleAfter)
		}
	}
}

type kvFeed struct {
	last time.Time
	seq  uint64
}

// vLLM publishes topic, big-endian sequence, and a MessagePack array
// [timestamp, events, rank]. Decode only event tags, never retain token IDs.
func (f *kvFeed) apply(k *kvRouter, name string, frames [][]byte, ttl time.Duration) bool {
	if len(frames) != 3 || len(frames[1]) != 8 || len(frames[2]) > 4<<20 {
		return false
	}
	dec := msgpack.NewDecoder(bytes.NewReader(frames[2]))
	n, err := dec.DecodeArrayLen()
	if err != nil || n < 2 || dec.Skip() != nil {
		return false
	}
	count, err := dec.DecodeArrayLen()
	if err != nil || count < 0 || count > 65536 {
		return false
	}
	seq := binary.BigEndian.Uint64(frames[1])
	reset := f.last.IsZero() || seq != f.seq+1 || time.Since(f.last) > ttl
	counts := make(map[string]uint64, 3)
	for range count {
		var tag struct {
			Type string `msgpack:"type"`
		}
		if dec.Decode(&tag) != nil {
			return false
		}
		switch tag.Type {
		case "BlockRemoved", "BlockStored":
		case "AllBlocksCleared":
			reset = true
		default:
			return false
		}
		counts[tag.Type]++
	}
	f.last = time.Now()
	f.seq = seq
	k.Lock()
	defer k.Unlock()
	if reset {
		k.epoch[name]++
		delete(k.discount, name)
	}
	if k.eventCounts == nil {
		k.eventCounts = make(map[string]map[string]uint64)
	}
	if k.eventCounts[name] == nil {
		k.eventCounts[name] = make(map[string]uint64)
	}
	for kind, n := range counts {
		k.eventCounts[name][kind] += n
	}
	if counts["BlockRemoved"] > 0 {
		k.discount[name] = f.last.Add(ttl)
	}
	return true
}
