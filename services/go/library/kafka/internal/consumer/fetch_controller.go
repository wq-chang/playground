package consumer

import (
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"go-services/library/gsync"
)

// fetchPauser is the complete set of Kafka fetch-control calls the package is
// allowed to make. *kgo.Client satisfies it.
//
// Ownership invariant: every Pause/Resume call in this package lives in
// FetchController. fetch_controller_owner_test.go fails the build if another
// production file references these methods.
type fetchPauser interface {
	PauseFetchTopics(topics ...string) []string
	ResumeFetchTopics(topics ...string)
	PauseFetchPartitions(topicPartitions map[string][]int32) map[string][]int32
	ResumeFetchPartitions(topicPartitions map[string][]int32)
	SetOffsets(offsets map[string]map[int32]kgo.EpochOffset)
}

// PauseInfo records why and when a topic was paused.
type PauseInfo struct {
	Cause    error
	PausedAt time.Time
}

// FetchController is the single owner of every Kafka pause/resume call and of
// the desired pause state. Callers report events; the controller reads the
// live partition pressure under its own lock and decides what to apply.
//
// Centralising the decision and the kgo call under one mutex removes the
// pause/resume ordering races that arise when two goroutines independently
// flip a flag and then call PauseFetchPartitions/ResumeFetchPartitions: the
// last Reconcile to take the lock always wins and always applies exactly the
// state it computed.
//
// Rules, all implemented in Reconcile:
//   - a closing/stopped partition is never paused (revoke/lost wins);
//   - a durably paused topic is never partition-paused;
//   - at/above the high watermark -> pause;
//   - at/below the low watermark -> resume;
//   - inside the band -> keep the previous desired state (hysteresis).
type FetchController struct {
	snapshot gsync.Value[map[string]PauseInfo]
	broker   fetchPauser
	now      func() time.Time
	topics   map[string]PauseInfo
	paused   map[Key]bool
	dropped  map[Key]int64
	mu       sync.Mutex
}

// NewFetchController creates the controller with an injectable clock and the
// Kafka client used for fetch control. broker must be non-nil.
func NewFetchController(now func() time.Time, broker fetchPauser) *FetchController {
	fc := &FetchController{
		topics:   make(map[string]PauseInfo),
		paused:   make(map[Key]bool),
		dropped:  make(map[Key]int64),
		broker:   broker,
		now:      now,
		snapshot: gsync.Value[map[string]PauseInfo]{},
		mu:       sync.Mutex{},
	}
	fc.snapshot.Store(map[string]PauseInfo{})
	return fc
}

// Reconcile applies the pause state dictated by the partition's current
// pressure. It is safe to call concurrently from the dispatcher and the
// partition worker; the controller's lock serialises both the decision and the
// kgo call, so a pause can never outlive the condition that caused it.
func (fc *FetchController) Reconcile(state *PartitionState) {
	if state == nil {
		return
	}

	fc.mu.Lock()
	defer fc.mu.Unlock()

	pressure := state.Pressure()
	key := state.Key()

	if !pressure.Accepting || fc.isTopicPausedLocked(key.Topic) {
		fc.setPartitionLocked(key, false)
		return
	}

	want := fc.paused[key]
	switch {
	case pressure.Buffered >= pressure.High:
		want = true
	case pressure.Buffered <= pressure.Low:
		want = false
	}
	fc.setPartitionLocked(key, want)
}

// ForgetPartitions clears desired state for partitions we no longer own and
// unconditionally resumes them. Revoke and loss must always leave kgo's sticky
// partition pause set clean, even if a backpressure pause landed concurrently.
func (fc *FetchController) ForgetPartitions(partitions map[string][]int32) {
	if len(partitions) == 0 {
		return
	}

	fc.mu.Lock()
	defer fc.mu.Unlock()

	for topic, ids := range partitions {
		for _, id := range ids {
			key := Key{Topic: topic, Partition: id}
			delete(fc.paused, key)
			delete(fc.dropped, key)
		}
	}
	fc.broker.ResumeFetchPartitions(partitions)
}

// PauseTopic durably pauses a topic (retry exhaustion / DLQ failure) and clears
// any per-partition backpressure pauses for it: kgo treats topic and partition
// pauses as independent sticky sets, so a leftover partition pause would still
// block fetching after the topic is resumed. Returns true when this call
// applied the pause for the first time.
func (fc *FetchController) PauseTopic(topic string, cause error) bool {
	return fc.pauseTopic(topic, cause, nil, 0)
}

// PauseTopicAt durably pauses a topic and records the offset that caused the
// pause as a resume floor, atomically under the controller lock. The floor is
// recorded even when a sibling partition already paused the topic, and a
// concurrent ResumeTopic can therefore never miss the failing record. It is
// used for at-least-once workers; at-most-once workers use PauseTopic because
// the failing record was committed before handling and must not be replayed.
// Returns true when this call applied the pause for the first time.
func (fc *FetchController) PauseTopicAt(topic string, cause error, key Key, offset int64) bool {
	return fc.pauseTopic(topic, cause, &key, offset)
}

func (fc *FetchController) pauseTopic(topic string, cause error, floor *Key, offset int64) bool {
	fc.mu.Lock()
	defer fc.mu.Unlock()

	first := false
	if _, ok := fc.topics[topic]; !ok {
		fc.topics[topic] = PauseInfo{Cause: cause, PausedAt: fc.now()}
		fc.snapshot.Store(maps.Clone(fc.topics))
		for key := range fc.dropped {
			if key.Topic == topic {
				delete(fc.dropped, key)
			}
		}
		fc.resumeTopicPartitionsLocked(topic)
		first = true
	}
	if floor != nil {
		if cur, ok := fc.dropped[*floor]; !ok || offset < cur {
			fc.dropped[*floor] = offset
		}
	}
	if first {
		fc.broker.PauseFetchTopics(topic)
	}
	return first
}

// ResumeTopic clears a durable topic pause. Before resuming, it rewinds the
// given partition offsets in kgo so the record whose failure paused the topic
// is retried. Partitions whose records were dropped or failed while the topic
// was paused but that have no tracked state are included from the
// dropped-offset floors. The seek happens while the topic is still paused, so
// no fetch can race it. The caller supplies epoch -1 offsets because the next
// record's epoch is not known; -1 disables kgo's truncation check and is the
// safe choice for a rewind.
//
// kgo documents SetOffsets as unsupported concurrent with a rebalance or a
// commit; this call is therefore best-effort. If the partition is revoked or
// re-assigned concurrently, kgo drops the seek and the partition restarts from
// the committed offset, which is still at or before the failed record. Returns
// true when a pause was removed.
func (fc *FetchController) ResumeTopic(topic string, offsets map[string]map[int32]kgo.EpochOffset) bool {
	fc.mu.Lock()
	defer fc.mu.Unlock()

	if _, ok := fc.topics[topic]; !ok {
		return false
	}

	for key, offset := range fc.dropped {
		if key.Topic != topic {
			continue
		}
		if offsets == nil {
			offsets = make(map[string]map[int32]kgo.EpochOffset)
		}
		if offsets[topic] == nil {
			offsets[topic] = make(map[int32]kgo.EpochOffset)
		}
		if cur, ok := offsets[topic][key.Partition]; !ok || offset < cur.Offset {
			offsets[topic][key.Partition] = kgo.EpochOffset{Epoch: -1, Offset: offset}
		}
		delete(fc.dropped, key)
	}

	if len(offsets) > 0 {
		fc.broker.SetOffsets(offsets)
	}

	delete(fc.topics, topic)
	fc.snapshot.Store(maps.Clone(fc.topics))
	fc.broker.ResumeFetchTopics(topic)
	return true
}

// MarkDroppedIfPaused records the earliest record offset skipped because its
// topic was paused, and reports whether the topic is still paused. It returns
// false when a concurrent ResumeTopic already cleared the pause; the caller
// must then keep the record instead of dropping it. Taking the controller lock
// makes the drop decision and the resume mutually exclusive: a record is either
// recorded for the seek or delivered, never silently lost in between.
func (fc *FetchController) MarkDroppedIfPaused(key Key, offset int64) bool {
	fc.mu.Lock()
	defer fc.mu.Unlock()

	if !fc.isTopicPausedLocked(key.Topic) {
		return false
	}
	if cur, ok := fc.dropped[key]; !ok || offset < cur {
		fc.dropped[key] = offset
	}
	return true
}

// IsTopicPaused reports whether a topic is durably paused. Lock-free.
func (fc *FetchController) IsTopicPaused(topic string) bool {
	_, ok := fc.snapshot.Load()[topic]
	return ok
}

// PausedTopics returns an immutable view of the durably paused topics.
func (fc *FetchController) PausedTopics() map[string]PauseInfo {
	return fc.snapshot.Load()
}

// ForgetAllPartitions clears every per-partition pause and resumes the
// partitions in kgo. It is called when a run shuts down so that a reused
// Consumer starts the next run with a clean kgo partition pause set. Durable
// topic pauses and their dropped-offset floors are preserved (they are cleared
// through ResumeTopic, not by a run restart); floors for any other topic are
// discarded as stale.
func (fc *FetchController) ForgetAllPartitions() {
	fc.mu.Lock()
	defer fc.mu.Unlock()

	// Keep floors for topics that are still durably paused: the topic pause
	// survives a Run restart, so its dropped-record floors are the only seek
	// source left after the partition states are cleaned. Floors for any other
	// topic are stale and are dropped.
	for key := range fc.dropped {
		if _, paused := fc.topics[key.Topic]; !paused {
			delete(fc.dropped, key)
		}
	}

	partitions := make(map[string][]int32, len(fc.paused))
	for key := range fc.paused {
		partitions[key.Topic] = append(partitions[key.Topic], key.Partition)
		delete(fc.paused, key)
	}
	if len(partitions) == 0 {
		return
	}
	fc.broker.ResumeFetchPartitions(partitions)
}

func (fc *FetchController) isTopicPausedLocked(topic string) bool {
	_, ok := fc.topics[topic]
	return ok
}

func (fc *FetchController) setPartitionLocked(key Key, want bool) {
	if fc.paused[key] == want {
		return
	}
	if want {
		fc.paused[key] = true
		fc.broker.PauseFetchPartitions(map[string][]int32{key.Topic: {key.Partition}})
		return
	}
	delete(fc.paused, key)
	fc.broker.ResumeFetchPartitions(map[string][]int32{key.Topic: {key.Partition}})
}

func (fc *FetchController) resumeTopicPartitionsLocked(topic string) {
	var ids []int32
	for key := range fc.paused {
		if key.Topic != topic {
			continue
		}
		ids = append(ids, key.Partition)
		delete(fc.paused, key)
	}
	if len(ids) == 0 {
		return
	}
	slices.Sort(ids)
	fc.broker.ResumeFetchPartitions(map[string][]int32{topic: ids})
}

// DropIfPaused reports whether a record at offset in key should be dropped
// because its topic is durably paused. When it returns true it records the
// offset as a resume floor under the controller lock; when it returns false the
// caller must keep and process the record (the pause was cleared or never
// applied). The lock-free fast path avoids the mutex for unpaused topics.
func (fc *FetchController) DropIfPaused(key Key, offset int64) bool {
	if !fc.IsTopicPaused(key.Topic) {
		return false
	}
	return fc.MarkDroppedIfPaused(key, offset)
}
