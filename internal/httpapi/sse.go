package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Dachacho/acp-connector/internal/provider"
)

const (
	sseHeartbeat       = 15 * time.Second
	sseReplayBytes     = 1 << 20 // replay ring budget per thread
	sseSubscriberQueue = 256
)

// --- hub ----------------------------------------------------------------

// ringEntry is one serialized, already-seq-stamped SSE payload kept for replay.
type ringEntry struct {
	seq  int64
	data []byte
}

// hubEvent is one pre-marshaled frame delivered to live subscribers. The
// embedded event keeps the typed fields available to callers that inspect it.
type hubEvent struct {
	provider.StreamEvent
	data []byte
}

// hub fans normalized StreamEvents out to SSE subscribers of one thread. It
// also keeps a bounded replay ring so a reconnecting client can resume from its
// Last-Event-ID instead of losing the events sent while it was away.
type hub struct {
	mu sync.Mutex
	// publishMu serializes publish calls end-to-end so sequence assignment,
	// out-of-lock JSON marshaling, ring append, and live fan-out stay ordered.
	publishMu    sync.Mutex
	next         uint64
	seq          int64
	subs         map[uint64]chan hubEvent
	ring         []ringEntry
	ringBytes    int
	lastActivity time.Time
	closed       bool
}

func newHub() *hub {
	return &hub{subs: make(map[uint64]chan hubEvent), lastActivity: time.Now()}
}

// evictIdle atomically marks the hub closed when it has no subscribers and has
// been quiet for longer than ttl, so a concurrent subscriber can never attach
// to a hub that is about to be discarded.
func (h *hub) evictIdle(now time.Time, ttl time.Duration) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) != 0 || now.Sub(h.lastActivity) <= ttl {
		return false
	}
	h.closed = true
	return true
}

// sseSubscription is one SSE client's channel plus the replay it missed.
type sseSubscription struct {
	events  <-chan hubEvent
	replay  []ringEntry
	evicted bool
	seq     int64
	cancel  func()
}

// subscribeFrom registers a subscriber and atomically captures the replay
// entries it needs, so no event can slip between replay and live streaming.
func (h *hub) subscribeFrom(after int64) *sseSubscription {
	h.publishMu.Lock()
	defer h.publishMu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()

	sub := &sseSubscription{seq: h.seq, cancel: func() {}}
	h.lastActivity = time.Now()
	if after > 0 {
		switch {
		case after > h.seq:
			// A cursor from before a restart (or a bogus future value) can
			// never be replayed.
			sub.evicted = true
		case len(h.ring) == 0:
			// Nothing retained: only resumable when the client already saw
			// the newest seq.
			sub.evicted = after < h.seq
		case after < h.ring[0].seq-1:
			// The frame immediately after the cursor was already evicted.
			sub.evicted = true
		default:
			for _, entry := range h.ring {
				if entry.seq > after {
					sub.replay = append(sub.replay, entry)
				}
			}
		}
	}

	h.next++
	id := h.next
	ch := make(chan hubEvent, sseSubscriberQueue)
	if h.closed {
		close(ch)
		sub.events = ch
		return sub
	}
	h.subs[id] = ch
	sub.events = ch
	sub.cancel = func() {
		h.mu.Lock()
		if existing, ok := h.subs[id]; ok {
			delete(h.subs, id)
			close(existing)
		}
		h.mu.Unlock()
	}
	return sub
}

// publish stamps the event with the thread's next sequence number, records it
// in the replay ring, and fans it out. A subscriber whose queue is full is
// removed and closed instead of silently losing events: the client reconnects
// with Last-Event-ID and replays the gap from the ring, including terminal
// events.
func (h *hub) publish(event provider.StreamEvent) provider.StreamEvent {
	h.publishMu.Lock()
	defer h.publishMu.Unlock()

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return event
	}
	h.lastActivity = time.Now()
	h.seq++
	event.Seq = h.seq
	h.mu.Unlock()

	// Marshal once per event, outside the hub lock, and share the payload with
	// the replay ring and every live subscriber.
	data, err := json.Marshal(event)

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return event
	}
	if err == nil {
		h.ring = append(h.ring, ringEntry{seq: event.Seq, data: data})
		h.ringBytes += len(data)
		for h.ringBytes > sseReplayBytes && len(h.ring) > 1 {
			h.ringBytes -= len(h.ring[0].data)
			h.ring[0] = ringEntry{}
			h.ring = h.ring[1:]
		}
	}
	frame := hubEvent{StreamEvent: event, data: data}
	for id, ch := range h.subs {
		select {
		case ch <- frame:
			continue
		default:
		}
		delete(h.subs, id)
		close(ch)
	}
	return event
}

func (h *hub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for id, ch := range h.subs {
		delete(h.subs, id)
		close(ch)
	}
}

// --- SSE ----------------------------------------------------------------

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if s.isClosed() {
		writeError(w, http.StatusServiceUnavailable, errServerClosed.Error())
		return
	}
	id := r.PathValue("id")
	s.startPublisher()
	if _, err := s.store.GetThread(id); err != nil {
		s.finishPublisher()
		writeStoreError(w, err, "thread not found")
		return
	}

	hub := s.hubFor(id)
	s.finishPublisher()
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	after := lastEventID(r)
	sub := hub.subscribeFrom(after)
	defer sub.cancel()

	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	// Resume first: replay everything the client missed while the hub kept
	// its queue full, or ask it to re-read the snapshot when the ring evicted.
	for _, entry := range sub.replay {
		if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", entry.seq, entry.data); err != nil {
			return
		}
	}
	if len(sub.replay) > 0 {
		flusher.Flush()
	}
	if sub.evicted {
		payload, err := json.Marshal(provider.StreamEvent{
			Type:     provider.EventSnapshotRequired,
			ThreadID: id,
			Seq:      sub.seq,
		})
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", sub.seq, payload); err != nil {
			return
		}
		flusher.Flush()
	}

	ticker := time.NewTicker(sseHeartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case frame, open := <-sub.events:
			if !open {
				return
			}
			data := frame.data
			if len(data) == 0 {
				event := frame.StreamEvent
				if event.ThreadID == "" {
					event.ThreadID = id
				}
				var err error
				data, err = json.Marshal(event)
				if err != nil {
					continue
				}
			}
			if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", frame.Seq, data); err != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// lastEventID reads the resume cursor. Browsers send it automatically in the
// Last-Event-ID header after a dropped EventSource; clients that reconnect
// manually use ?after=<seq>.
func lastEventID(r *http.Request) int64 {
	raw := strings.TrimSpace(r.URL.Query().Get("after"))
	if raw == "" {
		raw = strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	}
	if raw == "" {
		return 0
	}
	seq, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || seq < 0 {
		return 0
	}
	return seq
}
