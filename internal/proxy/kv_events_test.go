//go:build kv_events

package proxy

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/go-zeromq/zmq4"
	"github.com/vmihailenco/msgpack/v5"

	"elida/internal/config"
)

func TestKVEvents(t *testing.T) {
	k := newKV(config.KVConfig{})
	var feed kvFeed
	send := func(seq uint64, kind string) {
		payload, err := msgpack.Marshal([]any{1.0, []any{map[string]any{"type": kind, "block_hashes": []int{1, 2}}}, 0})
		if err != nil {
			t.Fatal(err)
		}
		if !feed.apply(k, "a", [][]byte{nil, binary.BigEndian.AppendUint64(nil, seq), payload}, time.Minute) {
			t.Fatal("event not decoded")
		}
	}
	send(1, "BlockStored")
	key := kvKey{digest: [32]byte{1}}
	k.remember(key, "a", 1)
	send(2, "BlockRemoved")
	if k.lookup(key).backend != "a" || k.confidence("a") >= 1 {
		t.Fatal("eviction should discount, not erase unrelated hints")
	}
	send(4, "BlockStored")
	if k.lookup(key).backend != "" {
		t.Fatal("missed sequence gap")
	}
	k.remember(key, "a", 1)
	send(5, "AllBlocksCleared")
	proxy := &Proxy{kv: k}
	view := proxy.KVEventCounts()
	if view["a"]["BlockStored"] != 2 || view["a"]["BlockRemoved"] != 1 || view["a"]["AllBlocksCleared"] != 1 {
		t.Fatalf("unexpected counts %v", view)
	}
	view["a"]["BlockStored"] = 0
	if proxy.KVEventCounts()["a"]["BlockStored"] != 2 {
		t.Fatal("snapshot shared mutable counts")
	}
	if k.lookup(key).backend != "" {
		t.Fatal("clear did not invalidate")
	}
	if feed.apply(k, "a", [][]byte{{}}, time.Minute) {
		t.Fatal("accepted incomplete frames")
	}
}

func TestKVEventSocket(t *testing.T) {
	pub := zmq4.NewPub(t.Context())
	if err := pub.Listen("tcp://127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pub.Close() }()
	k := newKV(config.KVConfig{Events: config.KVEvents{Topic: "kv", Endpoints: map[string]string{"a": "tcp://" + pub.Addr().String()}}})
	if err := k.startEvents(); err != nil {
		t.Fatal(err)
	}
	defer k.stop()
	payload, err := msgpack.Marshal([]any{1.0, []any{map[string]any{"type": "BlockRemoved", "block_hashes": []int{1, 2}}}})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 100 {
		time.Sleep(20 * time.Millisecond)
		if err := pub.SendMulti(zmq4.NewMsgFrom([]byte("kv"), binary.BigEndian.AppendUint64(nil, uint64(i)), payload)); err != nil {
			t.Fatal(err)
		}
		k.Lock()
		got := k.confidence("a")
		k.Unlock()
		if got < 1 {
			return
		}
	}
	t.Fatal("no eviction received")
}
