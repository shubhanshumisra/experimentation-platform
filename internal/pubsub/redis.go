package pubsub

import (
	"context"

	"github.com/redis/go-redis/v9"
)

// Redis adapts a go-redis client to Bus using Redis PUBLISH/SUBSCRIBE.
// Tested against a local Redis in redis_test.go (skipped when none answers).
type Redis struct {
	rdb *redis.Client
}

func NewRedis(rdb *redis.Client) *Redis { return &Redis{rdb: rdb} }

func (r *Redis) Publish(ctx context.Context, topic string, payload []byte) error {
	return r.rdb.Publish(ctx, topic, payload).Err()
}

func (r *Redis) Subscribe(ctx context.Context, topic string) (<-chan []byte, func(), error) {
	ps := r.rdb.Subscribe(ctx, topic)
	// Wait for the subscription to be confirmed so that a Publish right after
	// Subscribe returns is not lost.
	if _, err := ps.Receive(ctx); err != nil {
		_ = ps.Close()
		return nil, nil, err
	}
	out := make(chan []byte, 16)
	done := make(chan struct{})
	go func() {
		defer close(out)
		src := ps.Channel()
		for {
			select {
			case <-done:
				return
			case m, ok := <-src:
				if !ok {
					return
				}
				select {
				case out <- []byte(m.Payload):
				default:
				}
			}
		}
	}()
	cancel := func() {
		close(done)
		_ = ps.Close()
	}
	return out, cancel, nil
}
