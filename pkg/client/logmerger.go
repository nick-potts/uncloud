package client

import (
	"container/heap"
	"context"
	"iter"
	"time"

	"github.com/psviderski/uncloud/pkg/api"
)

// logMergerMaxInFlightPerStream limits how many entries each input stream can have in the processing queue before being
// throttled. This ensures fair interleaving between streams and prevents one fast stream from causing unbounded
// buffering while waiting for slower streams.
const (
	logMergerMaxInFlightPerStream = 100
	// logMergerHeartbeatDebounceInterval defines the minimum interval between deduplicated heartbeat entries emitted
	// by the LogMerger. Keep it in sync with logsHeartbeatInterval internal/machine/docker/server.go.
	logMergerHeartbeatDebounceInterval = 200 * time.Millisecond
)

// LogMergerOptions configures the behavior of LogMerger.
type LogMergerOptions struct {
	// StallTimeout specifies how long a stream can go without receiving any data before it's considered
	// stalled and excluded from watermark calculation. A zero timeout disables stall detection.
	StallTimeout time.Duration
	// StallCheckInterval specifies how often to check for stalled streams.
	StallCheckInterval time.Duration
}

// DefaultLogMergerOptions provides sensible default options that enable stall detection for LogMerger.
var DefaultLogMergerOptions = LogMergerOptions{
	StallTimeout:       10 * time.Second,
	StallCheckInterval: 1 * time.Second,
}

// LogMerger merges multiple log streams into a single chronologically ordered stream based on timestamps.
// It uses a low watermark algorithm to ensure proper ordering across streams.
// Heartbeat entries from streams advance the watermark to enable timely emission of buffered logs.
type LogMerger struct {
	streams []iter.Seq[api.ServiceLogEntry]
	opts    LogMergerOptions
}

// NewLogMerger creates a merger for existing service log channels.
func NewLogMerger(streams []<-chan api.ServiceLogEntry, opts LogMergerOptions) *LogMerger {
	m := &LogMerger{opts: opts}
	for _, ch := range streams {
		m.streams = append(m.streams, func(yield func(api.ServiceLogEntry) bool) {
			for entry := range ch {
				if !yield(entry) {
					return
				}
			}
		})
	}
	return m
}

// Stream starts merging and closes the output when all input streams close.
func (m *LogMerger) Stream() <-chan api.ServiceLogEntry {
	out := make(chan api.ServiceLogEntry)
	if len(m.streams) == 0 {
		close(out)
		return out
	}
	go m.run(context.Background(), out)
	return out
}

type mergerStream struct {
	slots        chan struct{}
	lastSeen     time.Time
	lastActivity time.Time
	metadata     *api.ServiceLogEntryMetadata
	stalled      bool
}

type queuedEntry struct {
	stream *mergerStream
	entry  api.ServiceLogEntry
	closed bool
}

// Each reader can look ahead far enough to report errors while older lines
// wait for the other streams. Only the merger changes the timeline.
func (s *mergerStream) read(ctx context.Context, entries iter.Seq[api.ServiceLogEntry], events chan<- queuedEntry) {
	for entry := range entries {
		select {
		case s.slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		select {
		case events <- queuedEntry{stream: s, entry: entry}:
		case <-ctx.Done():
			return
		}
	}
	select {
	case events <- queuedEntry{stream: s, closed: true}:
	case <-ctx.Done():
	}
}

func (m *LogMerger) run(ctx context.Context, out chan<- api.ServiceLogEntry) {
	defer close(out)
	events := make(chan queuedEntry)
	active := make(map[*mergerStream]bool, len(m.streams))
	for _, entries := range m.streams {
		s := &mergerStream{
			slots:        make(chan struct{}, logMergerMaxInFlightPerStream),
			lastActivity: time.Now(),
		}
		active[s] = true
		go s.read(ctx, entries, events)
	}

	var ticks <-chan time.Time
	if m.opts.StallTimeout > 0 && m.opts.StallCheckInterval > 0 {
		ticker := time.NewTicker(m.opts.StallCheckInterval)
		defer ticker.Stop()
		ticks = ticker.C
	}
	emit := func(entry api.ServiceLogEntry) {
		select {
		case out <- entry:
		case <-ctx.Done():
		}
	}

	var queue logsHeap
	var watermark, lastEmitted time.Time
	for len(active) > 0 && ctx.Err() == nil {
		var heartbeat *api.ServiceLogEntry
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			for s := range active {
				if !s.stalled && time.Since(s.lastActivity) > m.opts.StallTimeout {
					s.stalled = true
					entry := api.ServiceLogEntry{LogEntry: api.LogEntry{Err: api.ErrLogStreamStalled}}
					if s.metadata != nil {
						entry.Metadata = *s.metadata
					}
					emit(entry)
				}
			}
		case e := <-events:
			s := e.stream
			if e.closed {
				delete(active, s)
				break
			}
			s.lastActivity = time.Now()
			s.stalled = false
			if s.metadata == nil {
				s.metadata = &e.entry.Metadata
			}

			line := e.entry.Stream == api.LogStreamStdout || e.entry.Stream == api.LogStreamStderr
			if e.entry.Err != nil || line && e.entry.Timestamp.IsZero() {
				emit(e.entry)
				<-s.slots
				continue
			}
			if e.entry.Timestamp.After(s.lastSeen) {
				s.lastSeen = e.entry.Timestamp
			}
			if line {
				heap.Push(&queue, e)
			} else {
				<-s.slots
				if e.entry.Stream == api.LogStreamHeartbeat {
					heartbeat = &e.entry
				}
			}
		}

		// The slowest live source sets the watermark. Closing the last source flushes everything.
		first := true
		for s := range active {
			if !s.stalled && (first || s.lastSeen.Before(watermark)) {
				watermark = s.lastSeen
				first = false
			}
		}
		for len(queue) > 0 && (len(active) == 0 || !queue[0].entry.Timestamp.After(watermark)) {
			e := heap.Pop(&queue).(queuedEntry)
			emit(e.entry)
			lastEmitted = e.entry.Timestamp
			<-e.stream.slots
		}
		if heartbeat != nil && watermark.Sub(lastEmitted) >= logMergerHeartbeatDebounceInterval {
			heartbeat.Timestamp = watermark
			emit(*heartbeat)
			lastEmitted = watermark
		}
	}
}

// logsHeap is a min-heap (heap.Interface) of queued entries ordered by timestamp.
type logsHeap []queuedEntry

func (h *logsHeap) Len() int {
	return len(*h)
}

func (h *logsHeap) Less(i, j int) bool {
	return (*h)[i].entry.Timestamp.Before((*h)[j].entry.Timestamp)
}

func (h *logsHeap) Swap(i, j int) {
	(*h)[i], (*h)[j] = (*h)[j], (*h)[i]
}

func (h *logsHeap) Push(x any) {
	*h = append(*h, x.(queuedEntry))
}

func (h *logsHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}
