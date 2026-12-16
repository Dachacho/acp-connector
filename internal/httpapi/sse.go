package httpapi

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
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
	sseSubscriberQueue = 1024
	// maxSSEClients caps concurrent SSE subscribers across the whole server.
	maxSSEClients = 64
	// sseRingCompactMin is the minimum number of evicted head slots before the
	// replay ring's backing array is compacted (amortized O(1) per publish).
	sseRingCompactMin = 256
)

var (
	sseConnectedFrame = []byte(": connected\n\n")
	sseHeartbeatFrame = []byte("event: ping\ndata: {}\n\n")
)

// --- hub ----------------------------------------------------------------

// ringEntry is one serialized, already-seq-stamped SSE payload kept for replay.
// wire is the complete "id: <seq>\ndata: <json>\n\n" frame; data is the JSON
// sub-slice of wire, so both share one allocation.
type ringEntry struct {
	seq  int64
	data []byte
	wire []byte
}

// hubEvent is one pre-framed event delivered to live subscribers. The
// embedded event keeps the typed fields available to callers that inspect it.
// wire is shared (read-only) by the replay ring and every subscriber.
type hubEvent struct {
	provider.StreamEvent
	data []byte
	wire []byte
}

// sseEncoder is a reusable JSON encoder + scratch buffer for framing events.
type sseEncoder struct {
	buf bytes.Buffer
	enc *json.Encoder
}

var sseEncoderPool = sync.Pool{New: func() any {
	e := &sseEncoder{}
	e.enc = json.NewEncoder(&e.buf)
	return e
}}

const (
	sseIDPrefix   = "id: "
	sseDataPrefix = "\ndata: "
)

// encodeSSEFrame marshals value and frames it as one SSE event with the given
// id. It returns the full wire frame plus the JSON payload as a sub-slice, so
// the only per-event heap allocation is the exact-size wire slice.
func encodeSSEFrame(seq int64, value any) (wire, data []byte, err error) {
	e := sseEncoderPool.Get().(*sseEncoder)
	defer func() {
		// Do not retain pathologically large scratch buffers in the pool.
		if e.buf.Cap() <= 64<<10 {
			e.buf.Reset()
			sseEncoderPool.Put(e)
		}
	}()
	e.buf.Reset()
	var scratch [20]byte
	e.buf.WriteString(sseIDPrefix)
	e.buf.Write(strconv.AppendInt(scratch[:0], seq, 10))
	e.buf.WriteString(sseDataPrefix)
	start := e.buf.Len()
	// Encode appends exactly one trailing '\n', which ends the data line.
	if err := e.enc.Encode(value); err != nil {
		return nil, nil, err
	}
	end := e.buf.Len() - 1
	e.buf.WriteByte('\n')
	wire = append(make([]byte, 0, e.buf.Len()), e.buf.Bytes()...)
	return wire, wire[start:end], nil
}

// appendSSEFrame frames an already-marshaled JSON payload.
func appendSSEFrame(dst []byte, seq int64, data []byte) []byte {
	dst = append(dst, sseIDPrefix...)
	dst = strconv.AppendInt(dst, seq, 10)
	dst = append(dst, sseDataPrefix...)
	dst = append(dst, data...)
	return append(dst, '\n', '\n')
}

// hub fans normalized StreamEvents out to SSE subscribers of one thread. It
// also keeps a bounded replay ring so a reconnecting client can resume from its
// Last-Event-ID instead of losing the events sent while it was away.
type hub struct {
	mu sync.Mutex
	// publishMu serializes publish calls end-to-end so sequence assignment,
	// out-of-lock JSON marshaling, ring append, and live fan-out stay ordered.
	publishMu sync.Mutex
	next      uint64
	seq       int64
	subs      map[uint64]chan hubEvent
	// ring[ringHead:] holds the live replay entries. Evicted head slots are
	// zeroed and reclaimed by periodic compaction, so a long-lived thread's
	// backing array never grows without bound.
	ring         []ringEntry
	ringHead     int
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
	ring := h.ring[h.ringHead:]
	if after > 0 {
		switch {
		case after > h.seq:
			// A cursor from before a restart (or a bogus future value) can
			// never be replayed.
			sub.evicted = true
		case len(ring) == 0:
			// Nothing retained: only resumable when the client already saw
			// the newest seq.
			sub.evicted = after < h.seq
		case after < ring[0].seq-1:
			// The frame immediately after the cursor was already evicted.
			sub.evicted = true
		default:
			for _, entry := range ring {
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

	// Marshal and frame once per event, outside the hub lock, and share the
	// wire bytes with the replay ring and every live subscriber.
	wire, data, err := encodeSSEFrame(event.Seq, event)

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return event
	}
	if err == nil {
		h.appendRing(ringEntry{seq: event.Seq, data: data, wire: wire})
	}
	frame := hubEvent{StreamEvent: event, data: data, wire: wire}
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

// appendRing records one entry and evicts the oldest ones beyond the replay
// byte budget. Callers hold h.mu.
func (h *hub) appendRing(entry ringEntry) {
	h.ring = append(h.ring, entry)
	h.ringBytes += len(entry.data)
	for h.ringBytes > sseReplayBytes && len(h.ring)-h.ringHead > 1 {
		h.ringBytes -= len(h.ring[h.ringHead].data)
		h.ring[h.ringHead] = ringEntry{}
		h.ringHead++
	}
	// Compact once the dead head is at least half the slice: each live entry
	// is moved at most once per doubling, keeping publish amortized O(1).
	if h.ringHead >= sseRingCompactMin && h.ringHead*2 >= len(h.ring) {
		live := len(h.ring) - h.ringHead
		if cap(h.ring) > 4*live {
			// Release an oversized backing array left behind by a burst.
			compacted := make([]ringEntry, live, 2*live)
			copy(compacted, h.ring[h.ringHead:])
			h.ring = compacted
		} else {
			n := copy(h.ring, h.ring[h.ringHead:])
			clear(h.ring[n:])
			h.ring = h.ring[:n]
		}
		h.ringHead = 0
	}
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

// acquireSSEClient reserves one subscriber slot, reporting false when the
// server-wide cap is reached.
func (s *Server) acquireSSEClient() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := s.sseMaxClients
	if limit <= 0 {
		limit = maxSSEClients
	}
	if s.sseClients >= limit {
		return false
	}
	s.sseClients++
	return true
}

func (s *Server) releaseSSEClient() {
	s.mu.Lock()
	if s.sseClients > 0 {
		s.sseClients--
	}
	s.mu.Unlock()
}

// writeSSEFrame writes one live frame, framing it on the defensive slow path
// when hub.publish did not prebuild its wire bytes.
func writeSSEFrame(w http.ResponseWriter, frame hubEvent, threadID string) error {
	wire := frame.wire
	if len(wire) == 0 {
		event := frame.StreamEvent
		if event.ThreadID == "" {
			event.ThreadID = threadID
		}
		var err error
		wire, _, err = encodeSSEFrame(frame.Seq, event)
		if err != nil {
			return err
		}
	}
	_, err := w.Write(wire)
	return err
}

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
	if !s.acquireSSEClient() {
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "too many SSE subscribers")
		return
	}
	defer s.releaseSSEClient()
	// A stream opened with the mobile token ends when that token rotates.
	// Subscribing first and then rechecking the token closes the window
	// where a rotation lands between the auth check and this point.
	var revoked <-chan struct{}
	if s.mobileTokenRequest(r) {
		revoked = s.mobileRevokedCh()
		if subtle.ConstantTimeCompare([]byte(presentedToken(r)), []byte(s.effectiveMobileToken())) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	after := lastEventID(r)
	sub := hub.subscribeFrom(after)
	defer sub.cancel()

	_, _ = w.Write(sseConnectedFrame)
	flusher.Flush()

	// Resume first: replay everything the client missed while the hub kept
	// its queue full, or ask it to re-read the snapshot when the ring evicted.
	for _, entry := range sub.replay {
		if _, err := w.Write(entry.wire); err != nil {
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
		if _, err := w.Write(appendSSEFrame(nil, sub.seq, payload)); err != nil {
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
		case <-revoked:
			return
		case frame, open := <-sub.events:
			if !open {
				return
			}
			if err := writeSSEFrame(w, frame, id); err != nil {
				return
			}
			// Coalesce a burst: drain up to 31 more immediately available
			// frames and flush them together instead of one syscall per event.
		drain:
			for i := 0; i < 31; i++ {
				select {
				case next, open := <-sub.events:
					if !open {
						flusher.Flush()
						return
					}
					if err := writeSSEFrame(w, next, id); err != nil {
						return
					}
				default:
					break drain
				}
			}
			flusher.Flush()
		case <-ticker.C:
			if _, err := w.Write(sseHeartbeatFrame); err != nil {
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
