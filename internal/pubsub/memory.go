package pubsub

import (
	"context"
	"sync"
)

// Memory is an in-process Bus. Each subscriber has a small buffered channel;
// a full channel drops the message rather than blocking the publisher.
type Memory struct {
	mu   sync.RWMutex
	subs map[string]map[int]chan []byte
	next int
}

func NewMemory() *Memory { return &Memory{subs: map[string]map[int]chan []byte{}} }

func (m *Memory) Publish(_ context.Context, topic string, payload []byte) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ch := range m.subs[topic] {
		select {
		case ch <- payload:
		default: // slow subscriber: drop, the poll fallback covers it
		}
	}
	return nil
}

func (m *Memory) Subscribe(_ context.Context, topic string) (<-chan []byte, func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := make(chan []byte, 16)
	id := m.next
	m.next++
	if m.subs[topic] == nil {
		m.subs[topic] = map[int]chan []byte{}
	}
	m.subs[topic][id] = ch
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.subs[topic], id)
			m.mu.Unlock()
			close(ch)
		})
	}
	return ch, cancel, nil
}
