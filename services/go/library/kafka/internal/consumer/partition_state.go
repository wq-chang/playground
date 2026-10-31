package consumer

import (
	"context"
	"log/slog"
	"sync"

	"github.com/twmb/franz-go/pkg/kgo"
)

type partitionLifecycle int

const (
	partitionLifecycleRunning partitionLifecycle = iota
	partitionLifecycleClosing
	partitionLifecycleStopped
)

// PartitionPressure is a consistent snapshot of the queue watermarks and
// lifecycle state the FetchController needs to make a pause decision.
type PartitionPressure struct {
	Buffered  int
	High      int
	Low       int
	Accepting bool
}

// PartitionState owns the per-partition runtime state: a buffered record
// queue, commit-progress tracking, and lifecycle management.
type PartitionState struct {
	ctx                context.Context
	log                *slog.Logger
	queue              chan []*kgo.Record
	cancel             context.CancelFunc
	done               chan struct{}
	key                Key
	subscription       Subscription
	nextCommitOffset   kgo.EpochOffset
	committedOffset    kgo.EpochOffset
	resumeOffset       kgo.EpochOffset
	lifecycle          partitionLifecycle
	queueCloseOnce     sync.Once
	closeDoneOnce      sync.Once
	mu                 sync.Mutex
	bufferedRecords    int
	maxBufferedRecords int
	accepting          bool
	dirty              bool
}

// NewPartitionState creates one partition runtime state with a private queue,
// cancel function, done channel, and commit-progress state.
func NewPartitionState(
	parent context.Context,
	logger *slog.Logger,
	key Key,
	subscription Subscription,
	queueCapacity int,
) *PartitionState {
	if queueCapacity < 1 {
		queueCapacity = 1
	}
	stateCtx, cancel := context.WithCancel(parent)
	return &PartitionState{
		ctx:                stateCtx,
		queue:              make(chan []*kgo.Record, queueCapacity),
		cancel:             cancel,
		done:               make(chan struct{}),
		key:                key,
		subscription:       subscription,
		nextCommitOffset:   kgo.EpochOffset{Epoch: -1, Offset: -1},
		committedOffset:    kgo.EpochOffset{Epoch: -1, Offset: -1},
		resumeOffset:       kgo.EpochOffset{Epoch: -1, Offset: -1},
		queueCloseOnce:     sync.Once{},
		closeDoneOnce:      sync.Once{},
		mu:                 sync.Mutex{},
		log:                logger,
		maxBufferedRecords: queueCapacity,
		bufferedRecords:    0,
		accepting:          true,
		dirty:              false,
		lifecycle:          partitionLifecycleRunning,
	}
}

// Key returns the topic-partition key for this state.
func (s *PartitionState) Key() Key {
	return s.key
}

// Context returns the partition's context, which is cancelled when
// BeginClosing is called.
func (s *PartitionState) Context() context.Context {
	return s.ctx
}

// Subscription returns the subscription configuration for this partition.
func (s *PartitionState) Subscription() Subscription {
	return s.subscription
}

// Done returns a read-only channel that is closed when the worker runner
// has finished processing this partition.
func (s *PartitionState) Done() <-chan struct{} {
	return s.done
}

// TryEnqueue tries to enqueue a suffix of records without blocking.
// Returns the number of records enqueued and the total buffered count.
func (s *PartitionState) TryEnqueue(records []*kgo.Record) (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.accepting || len(records) == 0 {
		return 0, s.bufferedRecords
	}

	available := s.maxBufferedRecords - s.bufferedRecords
	if available <= 0 {
		return 0, s.bufferedRecords
	}
	if len(records) > available {
		records = records[:available]
	}

	// The channel send is guaranteed to succeed here: available > 0 means
	// bufferedRecords < maxBufferedRecords, and since each queued slice
	// contributes ≥1 to bufferedRecords, len(queue) < cap(queue) always holds.
	// The default branch exists only as defense against future bugs.
	select {
	case s.queue <- records:
		// Remember the first record ever queued: a partition paused before it
		// resolves anything still knows where to seek on resume. This is the
		// first unresolved offset until AdvanceCommitOffset moves it.
		if s.nextCommitOffset.Offset < 0 && len(records) > 0 {
			s.nextCommitOffset = kgo.EpochOffset{Epoch: records[0].LeaderEpoch, Offset: records[0].Offset}
		}
		s.bufferedRecords += len(records)
		return len(records), s.bufferedRecords
	default:
		return 0, s.bufferedRecords
	}
}

// Dequeue blocks until a batch of records is available, the queue is closed,
// or ctx is done. When both the queue is closed and ctx is cancelled (e.g.
// during shutdown), ctx cancellation takes priority and no records are
// returned — they remain in the queue and are discarded with the state.
func (s *PartitionState) Dequeue(ctx context.Context) ([]*kgo.Record, bool) {
	// Phase 1: non-blocking — if ctx is already done, return immediately.
	// This avoids dequeuing records during shutdown that would immediately
	// fail in the handler due to the cancelled context.
	select {
	case <-ctx.Done():
		return nil, false
	default:
	}

	// Phase 2: ctx is alive — block on queue data or future cancellation.
	select {
	case <-ctx.Done():
		return nil, false
	case records, ok := <-s.queue:
		if !ok {
			return nil, false
		}
		s.mu.Lock()
		s.bufferedRecords -= len(records)
		if s.bufferedRecords < 0 {
			s.log.WarnContext(
				s.ctx,
				"partition bufferedRecords went negative on dequeue — underflow bug",
				"topic", s.key.Topic,
				"partition", s.key.Partition,
				"dequeued", len(records),
				"buffered", s.bufferedRecords,
			)
			s.bufferedRecords = 0
		}
		s.mu.Unlock()
		return records, true
	}
}

// Pressure returns the partition's current buffering and lifecycle state.
// High is the buffered-record count at which the partition should be paused;
// Low is the count at which it should be resumed. High is clamped to at least
// 1 so a queueCapacity of 1 can still pause and resume.
func (s *PartitionState) Pressure() PartitionPressure {
	s.mu.Lock()
	defer s.mu.Unlock()
	return PartitionPressure{
		Buffered:  s.bufferedRecords,
		High:      max(1, s.maxBufferedRecords-1),
		Low:       s.maxBufferedRecords / 2,
		Accepting: s.accepting,
	}
}

// MarkUnresolved records the first record that failed and caused a durable
// topic pause. A resumed consumer seeks here when there is no earlier
// nextCommitOffset (for example, when the very first record of a partition is
// the one that failed).
func (s *PartitionState) MarkUnresolved(record *kgo.Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumeOffset = kgo.EpochOffset{Epoch: record.LeaderEpoch, Offset: record.Offset}
}

// NextOffset returns the earliest offset of a record that has not been
// resolved (the minimum of the commit cursor and the failed record), when the
// partition is still accepting work and the subscription is at-least-once. It
// is the offset a resumed consumer must seek back to in order to retry the
// record whose failure paused the topic. The epoch is the record's epoch;
// callers that do not know the next record's epoch should seek with epoch -1.
// At-most-once returns false for handled records because they are committed
// before processing and must never be replayed; records dropped before their
// commit are still covered by a dropped-offset floor (dispatcher or worker).
func (s *PartitionState) NextOffset() (kgo.EpochOffset, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.accepting || s.subscription.AckMode == AckModeAtMostOnce {
		return kgo.EpochOffset{}, false
	}

	next := s.nextCommitOffset
	if s.resumeOffset.Offset >= 0 && (next.Offset < 0 || s.resumeOffset.Offset < next.Offset) {
		next = s.resumeOffset
	}
	if next.Offset < 0 {
		return kgo.EpochOffset{}, false
	}
	return next, true
}

// AdvanceCommitOffset advances the next commit offset based on a successfully
// resolved record. Returns true if the offset was advanced.
func (s *PartitionState) AdvanceCommitOffset(record *kgo.Record) bool {
	nextOffset := kgo.EpochOffset{
		Epoch:  record.LeaderEpoch,
		Offset: record.Offset + 1,
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.nextCommitOffset.Less(nextOffset) {
		return false
	}

	s.nextCommitOffset = nextOffset
	s.dirty = true
	if s.resumeOffset.Offset >= 0 && s.resumeOffset.Offset < nextOffset.Offset {
		s.resumeOffset = kgo.EpochOffset{Epoch: -1, Offset: -1}
	}
	return true
}

// SnapshotDirtyOffset returns the current dirty offset if there is uncommitted
// progress. Returns false if no dirty offset exists.
func (s *PartitionState) SnapshotDirtyOffset() (kgo.EpochOffset, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.dirty || !s.committedOffset.Less(s.nextCommitOffset) {
		return kgo.EpochOffset{}, false
	}

	return s.nextCommitOffset, true
}

// MarkCommitted records a successful commit and returns whether the state is
// still dirty afterward.
func (s *PartitionState) MarkCommitted(offset kgo.EpochOffset) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.committedOffset.Less(offset) {
		s.committedOffset = offset
	}
	if !s.committedOffset.Less(s.nextCommitOffset) {
		s.dirty = false
	}
	return s.dirty
}

// BeginClosing moves the state into closing mode, stops accepting new work,
// and cancels the context so in-flight handlers detect the signal and exit.
// This prevents goroutine leaks when a handler hangs during drain timeout.
func (s *PartitionState) BeginClosing() {
	s.mu.Lock()

	if s.lifecycle == partitionLifecycleStopped {
		s.mu.Unlock()
		return
	}

	s.lifecycle = partitionLifecycleClosing
	s.accepting = false
	s.queueCloseOnce.Do(func() {
		close(s.queue)
	})

	s.mu.Unlock()

	s.cancel()
}

// MarkStopped marks the state as fully stopped and closes the done channel
// to signal observers (such as Finalize) that the partition has drained.
func (s *PartitionState) MarkStopped() {
	s.mu.Lock()
	s.lifecycle = partitionLifecycleStopped
	s.accepting = false
	s.mu.Unlock()

	s.closeDoneOnce.Do(func() {
		close(s.done)
	})
}
