package daemon

import (
	"context"
	"sync"
	"time"

	"github.com/hongzio/psps/internal/api"
)

// keepSentKeys is how long a message's key is known: longer than anyone
// waits to try one again.
const keepSentKeys = 10 * time.Minute

// sentKeys are messages by the key they were sent with. The zero value is
// ready.
type sentKeys struct {
	mu   sync.Mutex
	sent map[[2]string]*sentKey // by agent and key
}

type sentKey struct {
	done chan struct{} // closed once v and err are what came of it
	at   time.Time
	v    api.Sent
	err  error
}

// MessageOnce is MessageWith, once for a message's key: sent again, it
// answers what came of it the first time, waiting for that if it is still
// under way. One that failed may be sent again.
func (m *Manager) MessageOnce(ctx context.Context, id string, msg api.Message) (api.Sent, error) {
	if msg.Key == "" {
		return m.MessageWith(ctx, id, msg)
	}
	a, err := m.Agent(id)
	if err != nil {
		return api.Sent{}, err
	}
	k := &m.sentKeys
	key := [2]string{a.ID, msg.Key}
	k.mu.Lock()
	if was := k.sent[key]; was != nil {
		k.mu.Unlock()
		select {
		case <-was.done:
			return was.v, was.err
		case <-ctx.Done():
			return api.Sent{}, ctx.Err()
		}
	}
	now := time.Now()
	for old, s := range k.sent {
		if now.Sub(s.at) > keepSentKeys {
			delete(k.sent, old)
		}
	}
	if k.sent == nil {
		k.sent = map[[2]string]*sentKey{}
	}
	s := &sentKey{done: make(chan struct{}), at: now}
	k.sent[key] = s
	k.mu.Unlock()

	s.v, s.err = m.MessageWith(ctx, id, msg)
	if s.err != nil {
		k.mu.Lock()
		delete(k.sent, key)
		k.mu.Unlock()
	}
	close(s.done)
	return s.v, s.err
}
