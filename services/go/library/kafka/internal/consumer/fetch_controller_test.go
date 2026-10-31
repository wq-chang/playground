package consumer_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"go-services/library/assert"
	"go-services/library/kafka/internal/consumer"
	"go-services/library/require"
	"go-services/library/testlogger"
)

// fetchBrokerStub implements consumer.fetchPauser for tests. It records calls
// and mirrors the paused sets that kgo would maintain.
type fetchBrokerStub struct {
	onPause    func() // invoked before a partition pause is recorded (test hook)
	topics     map[string]bool
	parts      map[consumer.Key]bool
	calls      []string
	setOffsets []map[string]map[int32]kgo.EpochOffset
	mu         sync.Mutex
}

func newFetchBrokerStub() *fetchBrokerStub {
	return &fetchBrokerStub{
		onPause:    nil,
		calls:      nil,
		topics:     make(map[string]bool),
		parts:      make(map[consumer.Key]bool),
		setOffsets: nil,
		mu:         sync.Mutex{},
	}
}

func (s *fetchBrokerStub) PauseFetchTopics(topics ...string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, topic := range topics {
		s.calls = append(s.calls, "pause-topic:"+topic)
		s.topics[topic] = true
	}
	return nil
}

func (s *fetchBrokerStub) ResumeFetchTopics(topics ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, topic := range topics {
		s.calls = append(s.calls, "resume-topic:"+topic)
		delete(s.topics, topic)
	}
}

func (s *fetchBrokerStub) PauseFetchPartitions(parts map[string][]int32) map[string][]int32 {
	if s.onPause != nil {
		s.onPause() // run before taking the lock to avoid self-deadlock
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for topic, ids := range parts {
		for _, id := range ids {
			s.calls = append(s.calls, fmt.Sprintf("pause-part:%s:%d", topic, id))
			s.parts[consumer.Key{Topic: topic, Partition: id}] = true
		}
	}
	return nil
}

func (s *fetchBrokerStub) SetOffsets(offsets map[string]map[int32]kgo.EpochOffset) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "set-offsets")
	s.setOffsets = append(s.setOffsets, offsets)
}

func (s *fetchBrokerStub) ResumeFetchPartitions(parts map[string][]int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for topic, ids := range parts {
		for _, id := range ids {
			s.calls = append(s.calls, fmt.Sprintf("resume-part:%s:%d", topic, id))
			delete(s.parts, consumer.Key{Topic: topic, Partition: id})
		}
	}
}

func (s *fetchBrokerStub) snapshotCalls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func (s *fetchBrokerStub) isPartitionPaused(key consumer.Key) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.parts[key]
}

func (s *fetchBrokerStub) isTopicPaused(topic string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.topics[topic]
}

func (s *fetchBrokerStub) partitionPauseCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, call := range s.calls {
		if len(call) >= len("pause-part:") && call[:len("pause-part:")] == "pause-part:" {
			n++
		}
	}
	return n
}

func controllerState(t *testing.T, capacity int) *consumer.PartitionState {
	t.Helper()
	return consumer.NewPartitionState(
		context.Background(),
		testlogger.NewLogger(),
		consumer.Key{Topic: "t", Partition: 0},
		sub("t"),
		capacity,
	)
}

func enqueue(t *testing.T, state *consumer.PartitionState, n int) {
	t.Helper()
	records := make([]*kgo.Record, n)
	for i := range records {
		records[i] = makeRecord("t", 0, int64(i))
	}
	got, _ := state.TryEnqueue(records)
	require.Equal(t, got, n, "enqueue %d records", n)
}

func TestFetchController_PauseAtHighWatermark(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	state := controllerState(t, 8) // high=7, low=4

	enqueue(t, state, 7)
	fc.Reconcile(state)

	assert.True(t, broker.isPartitionPaused(consumer.Key{Topic: "t", Partition: 0}), "paused at high watermark")
	assert.Equal(t, broker.partitionPauseCount(), 1, "exactly one pause call")

	enqueue(t, state, 1)
	fc.Reconcile(state)
	assert.Equal(t, broker.partitionPauseCount(), 1, "reconcile must be idempotent while paused")
}

func TestFetchController_HysteresisHoldsPauseInsideBand(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	state := controllerState(t, 10) // high=9, low=5

	enqueue(t, state, 3)
	enqueue(t, state, 3)
	enqueue(t, state, 3) // three slices; buffered=9 -> pause
	fc.Reconcile(state)
	require.True(t, broker.isPartitionPaused(consumer.Key{Topic: "t", Partition: 0}), "paused at 9")

	if _, ok := state.Dequeue(context.Background()); !ok {
		t.Fatal("dequeue")
	} // buffered=6, inside the band (low=5, high=9)
	fc.Reconcile(state)
	assert.True(t, broker.isPartitionPaused(consumer.Key{Topic: "t", Partition: 0}), "still paused inside the band")
	assert.Equal(t, broker.partitionPauseCount(), 1, "no extra pause call")

	if _, ok := state.Dequeue(context.Background()); !ok {
		t.Fatal("dequeue")
	} // buffered=3 <= low
	fc.Reconcile(state)
	assert.False(t, broker.isPartitionPaused(consumer.Key{Topic: "t", Partition: 0}), "resumed at/below low watermark")
}

func TestFetchController_DrainToEmptyResumes(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	state := controllerState(t, 8)

	enqueue(t, state, 7)
	fc.Reconcile(state)
	require.True(t, broker.isPartitionPaused(consumer.Key{Topic: "t", Partition: 0}), "paused")

	if _, ok := state.Dequeue(context.Background()); !ok {
		t.Fatal("dequeue")
	} // one batch of 7 -> buffered=0
	fc.Reconcile(state)

	assert.False(t, broker.isPartitionPaused(consumer.Key{Topic: "t", Partition: 0}), "drained queue must resume")
	assert.Equal(t, broker.snapshotCalls(), []string{"pause-part:t:0", "resume-part:t:0"}, "resume must follow pause")
}

// TestFetchController_WorkerDrainRacingPauseCannotStrand is the P0 regression:
// the worker drains and reconciles while the dispatcher's pause is in flight.
// With a shared controller lock the worker's reconcile waits for the pause to
// finish, then sees the drained queue and resumes.
func TestFetchController_WorkerDrainRacingPauseCannotStrand(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	state := controllerState(t, 8)
	key := consumer.Key{Topic: "t", Partition: 0}

	var wg sync.WaitGroup
	wg.Add(1)
	broker.onPause = func() {
		go func() {
			defer wg.Done()
			if _, ok := state.Dequeue(context.Background()); !ok {
				return
			}
			fc.Reconcile(state)
		}()
	}

	enqueue(t, state, 7)
	fc.Reconcile(state) // calls onPause -> worker drains + reconciles
	wg.Wait()

	assert.False(t, broker.isPartitionPaused(key), "the drain must win over the racing pause")
	assert.Equal(t, broker.snapshotCalls(), []string{"pause-part:t:0", "resume-part:t:0"}, "pause must be followed by resume")
}

// TestFetchController_RevokeRacingPauseCannotStrand is the pre-existing revoke
// race, now covered by the same lock instead of a special-case undo.
func TestFetchController_RevokeRacingPauseCannotStrand(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	state := controllerState(t, 8)
	key := consumer.Key{Topic: "t", Partition: 0}

	var wg sync.WaitGroup
	wg.Add(1)
	broker.onPause = func() {
		go func() {
			defer wg.Done()
			fc.ForgetPartitions(map[string][]int32{"t": {0}})
		}()
	}

	enqueue(t, state, 7)
	fc.Reconcile(state)
	wg.Wait()

	assert.False(t, broker.isPartitionPaused(key), "revoke must clear the racing pause")
	assert.Equal(t, broker.snapshotCalls(), []string{"pause-part:t:0", "resume-part:t:0"}, "forget must resume")
}

func TestFetchController_ClosingPartitionNeverPauses(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	state := controllerState(t, 8)

	enqueue(t, state, 7)
	state.BeginClosing()
	fc.Reconcile(state)

	assert.Equal(t, broker.partitionPauseCount(), 0, "closing state must not be paused")
}

func TestFetchController_ForgetPartitionsClearsDesiredState(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	key := consumer.Key{Topic: "t", Partition: 0}

	state := controllerState(t, 8)
	enqueue(t, state, 7)
	fc.Reconcile(state)
	require.True(t, broker.isPartitionPaused(key), "paused before forget")

	fc.ForgetPartitions(map[string][]int32{"t": {0}})
	require.False(t, broker.isPartitionPaused(key), "forget resumes")

	// A new state for the same key (reassignment) must not inherit the pause.
	next := controllerState(t, 8)
	fc.Reconcile(next)
	assert.False(t, broker.isPartitionPaused(key), "fresh empty state must not be paused from stale desired state")
}

func TestFetchController_PauseTopicClearsPartitionPauses(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)

	state := controllerState(t, 8)
	enqueue(t, state, 7)
	fc.Reconcile(state)
	require.True(t, broker.isPartitionPaused(consumer.Key{Topic: "t", Partition: 0}), "partition paused")

	wasPaused := fc.PauseTopic("t", errors.New("exhausted"))
	assert.True(t, wasPaused, "first pause returns true")
	assert.False(t, fc.PauseTopic("t", errors.New("again")), "second pause is idempotent")
	assert.True(t, fc.IsTopicPaused("t"), "topic is paused")
	assert.True(t, broker.isTopicPaused("t"), "kgo topic pause applied")
	assert.False(t, broker.isPartitionPaused(consumer.Key{Topic: "t", Partition: 0}), "partition pause cleared")
}

func TestFetchController_PausedTopicBlocksPartitionPause(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	fc.PauseTopic("t", errors.New("exhausted"))

	state := controllerState(t, 8)
	enqueue(t, state, 7)
	fc.Reconcile(state)

	assert.Equal(t, broker.partitionPauseCount(), 0, "a paused topic is never partition-paused")
}

func TestFetchController_ResumeTopic(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	fc.PauseTopic("t", errors.New("exhausted"))

	assert.True(t, fc.ResumeTopic("t", nil), "resume removes the pause")
	assert.False(t, fc.ResumeTopic("t", nil), "second resume is a no-op")
	assert.False(t, fc.IsTopicPaused("t"), "topic no longer paused")
	assert.False(t, broker.isTopicPaused("t"), "kgo topic resume applied")
}

func TestFetchController_ResumeTopicSeeksBeforeResume(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	fc.PauseTopic("t", errors.New("exhausted"))

	offsets := map[string]map[int32]kgo.EpochOffset{
		"t": {0: {Epoch: -1, Offset: 42}},
	}
	assert.True(t, fc.ResumeTopic("t", offsets), "resume removes the pause")

	assert.Equal(t, broker.snapshotCalls(), []string{"pause-topic:t", "set-offsets", "resume-topic:t"},
		"the seek must happen while the topic is still paused, before the resume")
	require.Equal(t, len(broker.setOffsets), 1, "exactly one seek call")
	assert.Equal(t, broker.setOffsets[0], offsets, "seek payload")
}

// TestFetchController_ForgetAllPartitions covers run reuse: a partition paused
// for backpressure at shutdown must not stay paused in kgo for the next Run.
func TestFetchController_ForgetAllPartitions(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)

	for partition := int32(0); partition < 2; partition++ {
		state := consumer.NewPartitionState(
			context.Background(), testlogger.NewLogger(),
			consumer.Key{Topic: "t", Partition: partition}, sub("t"), 4,
		)
		enqueue(t, state, 3) // high=3 -> pause
		fc.Reconcile(state)
	}
	require.True(t, broker.isPartitionPaused(consumer.Key{Topic: "t", Partition: 0}), "partition 0 paused")
	require.True(t, broker.isPartitionPaused(consumer.Key{Topic: "t", Partition: 1}), "partition 1 paused")

	fc.ForgetAllPartitions()

	assert.False(t, broker.isPartitionPaused(consumer.Key{Topic: "t", Partition: 0}), "partition 0 resumed")
	assert.False(t, broker.isPartitionPaused(consumer.Key{Topic: "t", Partition: 1}), "partition 1 resumed")
	assert.Equal(t, broker.partitionPauseCount(), 2, "only the two pauses were applied")
}

func TestFetchController_PausedTopics(t *testing.T) {
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	cause := errors.New("dlt error")
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(clock, broker)

	require.NotNil(t, fc.PausedTopics(), "fresh snapshot is non-nil")
	require.Equal(t, len(fc.PausedTopics()), 0, "fresh snapshot is empty")

	fc.PauseTopic("topic-a", cause)
	snap := fc.PausedTopics()
	info, ok := snap["topic-a"]
	require.True(t, ok, "topic in snapshot")
	assert.ErrorIs(t, info.Cause, cause, "cause preserved")
	assert.Equal(t, info.PausedAt, now, "clock recorded")

	fc.PauseTopic("topic-b", cause)
	assert.Equal(t, len(snap), 1, "old snapshot is immutable")
}

func TestFetchController_DropIfPaused(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	key := consumer.Key{Topic: "t", Partition: 0}

	assert.False(t, fc.DropIfPaused(key, 7), "unpaused topic must not record a drop")

	fc.PauseTopic("t", errors.New("exhausted"))
	assert.True(t, fc.DropIfPaused(key, 9), "paused topic records the drop")
	assert.True(t, fc.DropIfPaused(key, 7), "smaller offset is accepted")
	assert.True(t, fc.DropIfPaused(key, 8), "returns true but does not lower the floor")

	assert.True(t, fc.ResumeTopic("t", nil), "resume")
	assert.Equal(t, broker.snapshotCalls(), []string{"pause-topic:t", "set-offsets", "resume-topic:t"},
		"the dropped floor must be seeked before the resume")
	require.Equal(t, len(broker.setOffsets), 1, "one seek")
	assert.Equal(t, broker.setOffsets[0], map[string]map[int32]kgo.EpochOffset{"t": {0: {Epoch: -1, Offset: 7}}},
		"seek to the earliest dropped offset")

	assert.False(t, fc.DropIfPaused(key, 11), "a resumed topic must not record drops")
}

func TestFetchController_ResumeTopicMergesDroppedFloors(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	fc.PauseTopic("t", errors.New("exhausted"))
	fc.MarkDroppedIfPaused(consumer.Key{Topic: "t", Partition: 0}, 7)
	fc.MarkDroppedIfPaused(consumer.Key{Topic: "t", Partition: 1}, 3)

	offsets := map[string]map[int32]kgo.EpochOffset{
		"t": {0: {Epoch: -1, Offset: 5}}, // state-derived offset is earlier than the floor
	}
	assert.True(t, fc.ResumeTopic("t", offsets), "resume")
	assert.Equal(t, broker.setOffsets[0], map[string]map[int32]kgo.EpochOffset{
		"t": {
			0: {Epoch: -1, Offset: 5},
			1: {Epoch: -1, Offset: 3},
		},
	}, "merge by minimum offset")
}

func TestFetchController_ForgetPartitionsClearsDroppedFloors(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	fc.PauseTopic("t", errors.New("exhausted"))
	fc.MarkDroppedIfPaused(consumer.Key{Topic: "t", Partition: 0}, 7)

	fc.ForgetPartitions(map[string][]int32{"t": {0}})

	assert.True(t, fc.ResumeTopic("t", nil), "resume")
	assert.Equal(t, broker.snapshotCalls(), []string{"pause-topic:t", "resume-part:t:0", "resume-topic:t"},
		"the forgotten floor must not be seeked")
}

func TestFetchController_ForgetAllPartitionsKeepsFloorsForPausedTopics(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	fc.PauseTopic("t", errors.New("exhausted"))
	fc.MarkDroppedIfPaused(consumer.Key{Topic: "t", Partition: 0}, 7)

	fc.ForgetAllPartitions()

	require.True(t, fc.ResumeTopic("t", nil), "resume")
	require.Equal(t, len(broker.setOffsets), 1, "a still-paused topic must keep its dropped floor across run shutdown")
	assert.Equal(t, broker.setOffsets[0], map[string]map[int32]kgo.EpochOffset{"t": {0: {Epoch: -1, Offset: 7}}},
		"seek to the kept floor")
}

func TestFetchController_PauseTopicAtRecordsFloorAtomically(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	key0 := consumer.Key{Topic: "t", Partition: 0}
	key1 := consumer.Key{Topic: "t", Partition: 1}

	require.True(t, fc.PauseTopicAt("t", errors.New("exhausted"), key0, 7), "first pause applies")
	require.False(t, fc.PauseTopicAt("t", errors.New("exhausted"), key1, 9), "sibling uses the existing pause")

	require.True(t, fc.ResumeTopic("t", nil), "resume")
	require.Equal(t, len(broker.setOffsets), 1, "one seek")
	assert.Equal(t, broker.setOffsets[0], map[string]map[int32]kgo.EpochOffset{
		"t": {
			0: {Epoch: -1, Offset: 7},
			1: {Epoch: -1, Offset: 9},
		},
	}, "both failing offsets are floored atomically")
}

func TestFetchController_ResumeTopicPrefersEarlierFloor(t *testing.T) {
	broker := newFetchBrokerStub()
	fc := consumer.NewFetchController(time.Now, broker)
	key := consumer.Key{Topic: "t", Partition: 0}
	fc.PauseTopic("t", errors.New("exhausted"))
	fc.MarkDroppedIfPaused(key, 3)

	offsets := map[string]map[int32]kgo.EpochOffset{"t": {0: {Epoch: -1, Offset: 9}}}
	require.True(t, fc.ResumeTopic("t", offsets), "resume")
	assert.Equal(t, broker.setOffsets[0], map[string]map[int32]kgo.EpochOffset{"t": {0: {Epoch: -1, Offset: 3}}},
		"a floor earlier than the state offset must win")
}
