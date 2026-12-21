// Package pubsub is the tiny publish/subscribe abstraction the config push
// rides on. Two implementations: an in-process bus (tests, single binary)
// and a Redis adapter (multi-instance deployments).
package pubsub

import "context"

// Bus delivers fire-and-forget messages on named topics. Delivery is at most
// once; subscribers that cannot keep up lose messages, which is fine because
// the assignment client re-fetches on every message and also polls.
type Bus interface {
	Publish(ctx context.Context, topic string, payload []byte) error
	// Subscribe returns a channel of payloads and a cancel func that closes it.
	Subscribe(ctx context.Context, topic string) (<-chan []byte, func(), error)
}
