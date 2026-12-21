package pubsub

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func roundTrip(t *testing.T, b Bus) {
	t.Helper()
	ctx := context.Background()
	ch, cancel, err := b.Subscribe(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Publish(ctx, "t", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-ch:
		if string(m) != "v1" {
			t.Fatalf("got %q", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no message")
	}
	cancel()
	if _, ok := <-ch; ok {
		t.Fatal("channel not closed after cancel")
	}
}

func TestMemory(t *testing.T) { roundTrip(t, NewMemory()) }

func TestMemoryDropsWhenFull(t *testing.T) {
	b := NewMemory()
	ch, cancel, _ := b.Subscribe(context.Background(), "t")
	defer cancel()
	for i := 0; i < 100; i++ {
		_ = b.Publish(context.Background(), "t", []byte("x")) // must never block
	}
	if len(ch) != cap(ch) {
		t.Fatalf("buffer %d/%d", len(ch), cap(ch))
	}
}

// TestRedis runs against a local Redis; skipped when none answers.
func TestRedis(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, DialTimeout: 500 * time.Millisecond})
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis not reachable at %s: %v", addr, err)
	}
	roundTrip(t, NewRedis(rdb))
}
