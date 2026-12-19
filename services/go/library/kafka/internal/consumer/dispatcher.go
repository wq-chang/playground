package consumer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// errCapacityWaitTimeout reports that a dispatch pass could not enqueue all
// records within the configured capacity wait. It is internal control flow, not
// an error: the undelivered records are carried into the next pass so the poll
// loop can release the rebalance block in the meantime.
var errCapacityWaitTimeout = errors.New("dispatch capacity wait timed out")

// PartitionBatch groups all polled records for one topic-partition.
type PartitionBatch struct {
	Key          Key
	Records      []*kgo.Record
	Subscription Subscription
}

type pendingBatch struct {
	batch PartitionBatch
	next  int
}

// Dispatcher owns partition batching and dispatch coordination. It groups
// polled records by topic-partition and enqueues them into partition workers.
// All backpressure pauses go through FetchController.
//
// Records that cannot be enqueued within the capacity timeout are retained and
// retried on the next Dispatch call instead of blocking the poll loop. The
// consumer polls with a short deadline while records are pending, so a full
// queue can never hold kgo's rebalance block for longer than the timeout.
type Dispatcher struct {
	router        *Router
	fetch         *FetchController
	registry      *PartitionRegistry
	startFn       func(*PartitionState)
	capacityCh    chan struct{}
	carry         []pendingBatch
	queueCapacity int
	capacityWait  time.Duration
	mu            sync.Mutex
}

// NewDispatcher creates a dispatcher with the given dependencies.
// startFn is called when a new partition worker needs to be started.
func NewDispatcher(
	router *Router,
	fetch *FetchController,
	registry *PartitionRegistry,
	startFn func(*PartitionState),
	queueCapacity int,
	capacityCh chan struct{},
) *Dispatcher {
	return &Dispatcher{
		router:        router,
		fetch:         fetch,
		registry:      registry,
		startFn:       startFn,
		capacityCh:    capacityCh,
		carry:         nil,
		queueCapacity: queueCapacity,
		capacityWait:  0,
		mu:            sync.Mutex{},
	}
}

// SetCapacityTimeout bounds how long a single Dispatch call may block waiting
// for queue capacity. Zero (the constructor default) waits until the context
// ends; New always installs a bound from WithDispatchTimeout. Must be called
// before the dispatcher is used.
func (d *Dispatcher) SetCapacityTimeout(timeout time.Duration) {
	d.capacityWait = timeout
}

// HasPending reports whether records are buffered in the dispatcher waiting for
// queue capacity. While true, the poll loop should poll with a short deadline so
// the carried records get retried promptly.
func (d *Dispatcher) HasPending() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.carry) > 0
}

// Clear drops every buffered (not yet enqueued) record. The records stay
// uncommitted, so at-least-once consumers replay them after the rebalance or
// restart that made them unsafe to dispatch.
func (d *Dispatcher) Clear() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.carry = nil
}

// Forget drops buffered records for the given topic-partitions (rebalance
// revoke or partition loss). Records for partitions we no longer own must never
// be enqueued, or the consumer could commit progress for one it lost.
//
// It is called from the rebalance callbacks, which the client's
// BlockRebalanceOnPoll gates behind AllowRebalance: a callback can never
// interleave with an in-flight Dispatch, so every batch a Dispatch takes is
// either stashed back (and therefore visible to a later Forget) or already
// enqueued before the revoke runs.
func (d *Dispatcher) Forget(partitions map[string][]int32) {
	if len(partitions) == 0 {
		return
	}

	dropped := make(map[Key]struct{}, len(partitions))
	for topic, ids := range partitions {
		for _, id := range ids {
			dropped[Key{Topic: topic, Partition: id}] = struct{}{}
		}
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	kept := d.carry[:0]
	for _, pending := range d.carry {
		if _, drop := dropped[pending.batch.Key]; drop {
			continue
		}
		kept = append(kept, pending)
	}
	clear(d.carry[len(kept):])
	if len(kept) == 0 {
		d.carry = nil
		return
	}
	d.carry = kept
}

// Dispatch partitions a poll result and enqueues records into partition workers.
// parentCtx is the run lifecycle context — partition-worker contexts derive
// from it so that Fail/Stop cancellation cascades to all workers.
// Returns an error if a fatal dispatch error occurs (not context.Canceled).
//
// When capacity is exhausted for longer than the configured capacity timeout,
// Dispatch returns nil with the remaining records buffered internally; they are
// enqueued by a later call. That keeps the poll loop free to call
// AllowRebalance instead of being parked in here past the group's rebalance
// timeout.
func (d *Dispatcher) Dispatch(
	ctx context.Context,
	parentCtx context.Context,
	records []*kgo.Record,
) error {
	batches, err := d.groupByPartition(records)
	if err != nil {
		return err
	}

	pending := d.takePending(batches)
	if len(pending) == 0 {
		return nil
	}

	for len(pending) > 0 {
		progressed := false
		nextPending := make([]pendingBatch, 0, len(pending))

		for _, cursor := range pending {
			// DropIfPaused returns false when a concurrent ResumeTopic already
			// cleared the pause, in which case the records are delivered.
			if d.fetch.DropIfPaused(cursor.batch.Key, cursor.batch.Records[cursor.next].Offset) {
				progressed = true
				continue
			}

			state, created, err := d.registry.GetOrCreate(
				parentCtx,
				cursor.batch.Key,
				cursor.batch.Subscription,
				d.queueCapacity,
			)
			if err != nil {
				return err
			}
			if created {
				d.startFn(state)
			}

			for cursor.next < len(cursor.batch.Records) {
				enqueued, _ := state.TryEnqueue(cursor.batch.Records[cursor.next:])
				if enqueued == 0 {
					if !state.Pressure().Accepting {
						// Partition is closing (revoke or loss): the batch can never
						// be enqueued. Drop it here rather than carrying it forever;
						// the records stay uncommitted and are replayed after the
						// rebalance.
						progressed = true
						break
					}
					nextPending = append(nextPending, cursor)
					break
				}
				progressed = true
				cursor.next += enqueued
				d.fetch.Reconcile(state)
			}
		}

		if len(nextPending) == 0 {
			return nil
		}
		if !progressed {
			if err := d.waitForCapacity(ctx); err != nil {
				if errors.Is(err, errCapacityWaitTimeout) {
					// Hand the remainder to the next pass so the caller can
					// release the rebalance block. Nothing is dropped.
					d.stashPending(nextPending)
					return nil
				}
				return err
			}
		}
		pending = nextPending
	}

	return nil
}

// takePending prepends carried-over batches to freshly polled ones. For a given
// partition the carried batch normally holds older offsets than anything in
// records. The one exception is Consumer.ResumeTopic, which seeks a partition
// back to its dropped-offset floor: a carried batch may then overlap the
// replayed range and per-partition order can regress once. That is acceptable
// under at-least-once delivery (duplicates, never loss).
func (d *Dispatcher) takePending(batches []PartitionBatch) []pendingBatch {
	d.mu.Lock()
	defer d.mu.Unlock()

	pending := make([]pendingBatch, 0, len(d.carry)+len(batches))
	pending = append(pending, d.carry...)
	d.carry = nil
	for _, batch := range batches {
		pending = append(pending, pendingBatch{batch: batch, next: 0})
	}
	return pending
}

func (d *Dispatcher) stashPending(pending []pendingBatch) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.carry = pending
}

// waitForCapacity waits for queue capacity, bounded by the configured timeout.
// A zero timeout waits until the context ends.
func (d *Dispatcher) waitForCapacity(ctx context.Context) error {
	if d.capacityWait <= 0 {
		return d.WaitForCapacity(ctx)
	}

	timer := time.NewTimer(d.capacityWait)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-d.capacityCh:
		return nil
	case <-timer.C:
		return errCapacityWaitTimeout
	}
}

// groupByPartition builds PartitionBatches from polled records, skipping
// paused topics and looking up subscriptions from the router.
func (d *Dispatcher) groupByPartition(records []*kgo.Record) ([]PartitionBatch, error) {
	subscriptions := d.router.Snapshot()
	indexByKey := make(map[Key]int)
	batches := make([]PartitionBatch, 0)

	for _, record := range records {
		key := Key{Topic: record.Topic, Partition: record.Partition}
		if d.fetch.DropIfPaused(key, record.Offset) {
			continue
		}

		subscription, ok := subscriptions[record.Topic]
		if !ok {
			return nil, fmt.Errorf("failed to map topic to subscription: %s", record.Topic)
		}

		index, ok := indexByKey[key]
		if !ok {
			index = len(batches)
			indexByKey[key] = index
			batches = append(batches, PartitionBatch{
				Key:          key,
				Subscription: subscription,
				Records:      make([]*kgo.Record, 0, 1),
			})
		}
		batches[index].Records = append(batches[index].Records, record)
	}

	return batches, nil
}

// WaitForCapacity blocks until capacity becomes available or the context is done.
func (d *Dispatcher) WaitForCapacity(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-d.capacityCh:
		return nil
	}
}
