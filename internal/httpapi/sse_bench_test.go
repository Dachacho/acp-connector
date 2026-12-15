package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"sync"
	"testing"

	"github.com/Dachacho/acp-connector/internal/provider"
)

func benchEvent() provider.StreamEvent {
	return provider.StreamEvent{
		Type:     provider.EventTextDelta,
		ThreadID: "thr_0123456789abcdef",
		TurnID:   "turn_0123456789",
		Text:     "The quick brown fox jumps over the lazy dog <tag> & more text.",
	}
}

// wantWire is the reference framing the old fmt.Fprintf path produced.
func wantWire(t testing.TB, event provider.StreamEvent) []byte {
	t.Helper()
	data, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(fmt.Sprintf("id: %d\ndata: %s\n\n", event.Seq, data))
}

func TestSSEWireFrameMatchesLegacyFormat(t *testing.T) {
	h := newHub()
	defer h.close()
	sub := h.subscribeFrom(0)
	defer sub.cancel()

	for i := 0; i < 3; i++ {
		published := h.publish(benchEvent())
		want := wantWire(t, published)

		frame := <-sub.events
		if !bytes.Equal(frame.wire, want) {
			t.Fatalf("live wire = %q, want %q", frame.wire, want)
		}
		if !bytes.Equal(frame.data, want[len("id: ")+len(strconv.FormatInt(published.Seq, 10))+len("\ndata: "):len(want)-2]) {
			t.Fatalf("data sub-slice = %q", frame.data)
		}
		var decoded provider.StreamEvent
		if err := json.Unmarshal(frame.data, &decoded); err != nil || decoded.Seq != published.Seq {
			t.Fatalf("data decode = %+v (%v)", decoded, err)
		}
	}

	replay := h.subscribeFrom(1)
	defer replay.cancel()
	if len(replay.replay) != 2 {
		t.Fatalf("replay = %d entries, want 2", len(replay.replay))
	}
	for _, entry := range replay.replay {
		event := benchEvent()
		event.Seq = entry.seq
		if !bytes.Equal(entry.wire, wantWire(t, event)) {
			t.Fatalf("replay wire = %q", entry.wire)
		}
	}

	if got := appendSSEFrame(nil, 42, []byte(`{"a":1}`)); string(got) != "id: 42\ndata: {\"a\":1}\n\n" {
		t.Fatalf("appendSSEFrame = %q", got)
	}
}

// A long-lived thread publishing far past the replay budget must keep both the
// retained bytes and the ring's backing array bounded.
func TestHubRingBackingArrayBounded(t *testing.T) {
	h := newHub()
	defer h.close()
	event := benchEvent()
	event.Text = string(bytes.Repeat([]byte("x"), 400))

	const total = 40000 // ~18 MiB published against a 1 MiB budget
	maxCap := 0
	for i := 0; i < total; i++ {
		h.publish(event)
		h.mu.Lock()
		maxCap = max(maxCap, cap(h.ring))
		h.mu.Unlock()
	}

	h.mu.Lock()
	live := h.ring[h.ringHead:]
	liveLen, head, capacity, bytesHeld := len(live), h.ringHead, cap(h.ring), h.ringBytes
	firstSeq, lastSeq := live[0].seq, live[len(live)-1].seq
	for i := 0; i < head; i++ {
		if h.ring[i].wire != nil || h.ring[i].data != nil {
			h.mu.Unlock()
			t.Fatalf("evicted slot %d still references its payload", i)
		}
	}
	h.mu.Unlock()

	if bytesHeld > sseReplayBytes {
		t.Errorf("ringBytes = %d, exceeds budget %d", bytesHeld, sseReplayBytes)
	}
	if lastSeq != total || lastSeq-firstSeq+1 != int64(liveLen) {
		t.Errorf("live window seq %d..%d with %d entries is not contiguous", firstSeq, lastSeq, liveLen)
	}
	// Live entries ≈ 2.2k; the slice must not track the 40k published.
	if bound := 4*liveLen + 2*sseRingCompactMin; maxCap > bound || head > max(liveLen, sseRingCompactMin) {
		t.Errorf("ring cap peaked at %d (now %d, head %d, live %d), bound %d", maxCap, capacity, head, liveLen, bound)
	}

	// The oldest retained frame is still replayable after compaction.
	sub := h.subscribeFrom(firstSeq - 1)
	defer sub.cancel()
	if sub.evicted || len(sub.replay) != liveLen || sub.replay[0].seq != firstSeq {
		t.Errorf("replay after compaction = evicted %v len %d", sub.evicted, len(sub.replay))
	}
	if evicted := h.subscribeFrom(firstSeq - 2); !evicted.evicted {
		t.Error("cursor before the retained window did not request a snapshot")
	} else {
		evicted.cancel()
	}
}

// Concurrent publishers and subscribers: every subscriber that is not closed
// as slow sees a gap-free, strictly increasing sequence with matching wire ids.
func TestHubConcurrentPublishFanout(t *testing.T) {
	const publishers, perPublisher, subscribers = 4, 500, 8
	h := newHub()

	type result struct {
		received int
		err      error
	}
	results := make(chan result, subscribers)
	var ready sync.WaitGroup
	for i := 0; i < subscribers; i++ {
		ready.Add(1)
		go func() {
			sub := h.subscribeFrom(0)
			defer sub.cancel()
			ready.Done()
			var last int64
			n := 0
			for frame := range sub.events {
				n++
				if frame.Seq != last+1 {
					results <- result{n, fmt.Errorf("seq %d after %d", frame.Seq, last)}
					for range sub.events {
					}
					return
				}
				prefix := "id: " + strconv.FormatInt(frame.Seq, 10) + "\ndata: "
				if !bytes.HasPrefix(frame.wire, []byte(prefix)) || !bytes.HasSuffix(frame.wire, []byte("\n\n")) {
					results <- result{n, fmt.Errorf("bad wire %q", frame.wire)}
					for range sub.events {
					}
					return
				}
				last = frame.Seq
			}
			results <- result{received: n}
		}()
	}
	ready.Wait()

	var pubs sync.WaitGroup
	for p := 0; p < publishers; p++ {
		pubs.Add(1)
		go func() {
			defer pubs.Done()
			for i := 0; i < perPublisher; i++ {
				h.publish(benchEvent())
			}
		}()
	}
	pubs.Wait()
	h.close()

	full := 0
	for i := 0; i < subscribers; i++ {
		r := <-results
		if r.err != nil {
			t.Error(r.err)
		}
		if r.received == publishers*perPublisher {
			full++
		}
	}
	if h.seq != publishers*perPublisher {
		t.Errorf("hub seq = %d, want %d", h.seq, publishers*perPublisher)
	}
	t.Logf("%d/%d subscribers received all %d frames (others were closed as slow and would replay)",
		full, subscribers, publishers*perPublisher)
}

// --- benchmarks -----------------------------------------------------------

func BenchmarkHubPublish(b *testing.B) {
	h := newHub()
	defer h.close()
	event := benchEvent()
	b.ReportAllocs()
	for b.Loop() {
		h.publish(event)
	}
}

// BenchmarkHubPublishFanout measures publish plus the per-subscriber work
// handleEvents does for each frame (one Write of the shared wire bytes).
// Subscribers are drained inline so none is ever closed as slow and every
// iteration delivers exactly one frame per subscriber.
func BenchmarkHubPublishFanout(b *testing.B) {
	for _, subs := range []int{1, 8, 32} {
		b.Run("subs="+strconv.Itoa(subs), func(b *testing.B) {
			h := newHub()
			defer h.close()
			chans := make([]<-chan hubEvent, subs)
			for i := range chans {
				sub := h.subscribeFrom(0)
				defer sub.cancel()
				chans[i] = sub.events
			}
			event := benchEvent()
			b.ReportAllocs()
			for b.Loop() {
				h.publish(event)
				for _, ch := range chans {
					frame, ok := <-ch
					if !ok {
						b.Fatal("subscriber closed")
					}
					_, _ = io.Discard.Write(frame.wire)
				}
			}
		})
	}
}

// BenchmarkSSEFrameWrite compares the per-subscriber cost of the old
// fmt.Fprintf framing with writing the pre-built wire bytes.
func BenchmarkSSEFrameWrite(b *testing.B) {
	event := benchEvent()
	event.Seq = 123456
	data, _ := json.Marshal(event)
	wire := appendSSEFrame(nil, event.Seq, data)

	b.Run("fmt.Fprintf", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = fmt.Fprintf(io.Discard, "id: %d\ndata: %s\n\n", event.Seq, data)
		}
	})
	b.Run("wire.Write", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = io.Discard.Write(wire)
		}
	})
}

// BenchmarkSSEEncode compares the old json.Marshal + per-subscriber framing
// with the pooled single-allocation encoder used by hub.publish.
func BenchmarkSSEEncode(b *testing.B) {
	event := benchEvent()
	event.Seq = 123456
	b.Run("json.Marshal", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = json.Marshal(event)
		}
	})
	b.Run("encodeSSEFrame", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _, _ = encodeSSEFrame(event.Seq, event)
		}
	})
}
