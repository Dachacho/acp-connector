package provider

import "sync"

// sessionBroker fans provider events out to subscribers keyed by session id.
// The provider mutex is never held across channel sends.
type sessionBroker[T any] struct {
	mu     sync.Mutex
	subs   map[string]map[uint64]chan T
	nextID uint64
}

func newSessionBroker[T any]() *sessionBroker[T] {
	return &sessionBroker[T]{subs: make(map[string]map[uint64]chan T)}
}

func (b *sessionBroker[T]) subscribe(sessionID string) (<-chan T, func()) {
	b.mu.Lock()
	if b.subs == nil {
		b.subs = make(map[string]map[uint64]chan T)
	}
	b.nextID++
	id := b.nextID
	ch := make(chan T, 1024)
	if b.subs[sessionID] == nil {
		b.subs[sessionID] = make(map[uint64]chan T)
	}
	b.subs[sessionID][id] = ch
	b.mu.Unlock()

	unsubscribe := func() {
		b.mu.Lock()
		if m := b.subs[sessionID]; m != nil {
			delete(m, id)
			if len(m) == 0 {
				delete(b.subs, sessionID)
			}
		}
		b.mu.Unlock()
	}
	return ch, unsubscribe
}

// publish sends value to every subscriber of sessionIDs, deduplicating a
// channel registered to more than one of them. When evict is true, a full
// channel drops its oldest queued frame and retries so critical frames are not
// lost.
func (b *sessionBroker[T]) publish(sessionIDs []string, value T, evict bool) {
	fanOut(b.targets(sessionIDs...), value, evict)
}

// broadcast sends value to every subscriber of every session.
func (b *sessionBroker[T]) broadcast(value T, evict bool) {
	b.mu.Lock()
	targets := make([]chan T, 0, len(b.subs))
	for _, subs := range b.subs {
		for _, ch := range subs {
			targets = append(targets, ch)
		}
	}
	b.mu.Unlock()
	fanOut(targets, value, evict)
}

func (b *sessionBroker[T]) targets(sessionIDs ...string) []chan T {
	b.mu.Lock()
	defer b.mu.Unlock()

	var targets []chan T
	var seen map[chan T]struct{}
	for _, sessionID := range sessionIDs {
		subs := b.subs[sessionID]
		if len(subs) == 0 {
			continue
		}
		if len(sessionIDs) == 1 {
			targets = make([]chan T, 0, len(subs))
			for _, ch := range subs {
				targets = append(targets, ch)
			}
			continue
		}
		if seen == nil {
			seen = make(map[chan T]struct{}, 2)
		}
		for _, ch := range subs {
			if _, ok := seen[ch]; ok {
				continue
			}
			seen[ch] = struct{}{}
			targets = append(targets, ch)
		}
	}
	return targets
}

func fanOut[T any](targets []chan T, value T, evict bool) {
	for _, ch := range targets {
		select {
		case ch <- value:
		default:
			if evict {
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- value:
				default:
				}
			}
		}
	}
}
