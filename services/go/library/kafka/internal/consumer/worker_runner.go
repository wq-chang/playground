package consumer

import (
	"context"
	"log/slog"

	"github.com/twmb/franz-go/pkg/kgo"
)

// WorkerRunner manages per-partition worker goroutines and their lifecycle.
// It owns the process semaphore for bounding concurrent handler execution.
type WorkerRunner struct {
	run        *RunState
	committer  *Committer
	executor   *RecordExecutor
	registry   *PartitionRegistry
	fetch      *FetchController
	logger     *slog.Logger
	processSem chan struct{}
	capacityCh chan struct{}
	dlqWriter  func(ctx context.Context, record *kgo.Record) error
}

// NewWorkerRunner creates a worker runner with the given dependencies.
// capacityCh is signaled (non-blocking) when a batch is dequeued so the
// dispatcher can retry stalled dispatches. dlqWriter publishes enriched
// records to the DLQ topic.
func NewWorkerRunner(
	logger *slog.Logger,
	run *RunState,
	committer *Committer,
	executor *RecordExecutor,
	registry *PartitionRegistry,
	fetch *FetchController,
	maxConcurrent int,
	capacityCh chan struct{},
	dlqWriter func(ctx context.Context, record *kgo.Record) error,
) *WorkerRunner {
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	return &WorkerRunner{
		run:        run,
		committer:  committer,
		executor:   executor,
		registry:   registry,
		fetch:      fetch,
		logger:     logger,
		processSem: make(chan struct{}, maxConcurrent),
		capacityCh: capacityCh,
		dlqWriter:  dlqWriter,
	}
}

// Start launches a goroutine for this partition under the run's wait group.
func (wr *WorkerRunner) Start(state *PartitionState) {
	wr.run.Go(func() {
		wr.partitionLoop(state)
	})
}

func (wr *WorkerRunner) partitionLoop(state *PartitionState) {
	defer state.MarkStopped()

	for {
		records, ok := state.Dequeue(state.Context())
		if !ok {
			return
		}

		// The controller owns the backpressure decision: it reads the live
		// queue pressure and applies the kgo pause/resume under one lock, so a
		// drain that races an in-flight pause cannot leave a stale pause.
		wr.fetch.Reconcile(state)

		select {
		case wr.capacityCh <- struct{}{}:
		default:
		}

		if state.Subscription().BatchHandler != nil {
			wr.processBatch(state.Context(), state, records)
		} else {
			wr.processRecords(state.Context(), state, records)
		}
	}
}

func (wr *WorkerRunner) processRecords(
	ctx context.Context,
	state *PartitionState,
	records []*kgo.Record,
) {
	var lastResolved *kgo.Record

	for _, record := range records {
		if wr.fetch.DropIfPaused(state.Key(), record.Offset) {
			continue
		}

		if state.Subscription().AckMode == AckModeAtMostOnce {
			if err := wr.committer.CommitRecords(ctx, record); err != nil {
				if ctx.Err() != nil {
					// Partition is closing (rebalance revoke or shutdown) — the
					// commit failed because of cancellation, not Kafka.
					return
				}
				wr.run.Fail(err)
				return
			}
		}

		if err := wr.acquireProcessSlot(ctx); err != nil {
			if lastResolved != nil && wr.registry.AdvanceStateCommitOffset(state, lastResolved) {
				wr.committer.RequestFlush()
			}
			return
		}
		result := wr.executor.ExecuteRecord(ctx, state.Subscription(), record, wr.dlqWriter)
		wr.releaseProcessSlot()

		if result.PauseTopic {
			// Error level on purpose: a durably paused topic stops consuming
			// until ResumeTopic or a restart, so it must be impossible to miss
			// in an operator's log stream.
			wr.logger.ErrorContext(
				ctx,
				"kafka topic paused after retry exhaustion; topic stays paused until ResumeTopic or restart",
				"topic", record.Topic,
				"partition", record.Partition,
				"offset", record.Offset,
				"err", result.Cause,
			)
			// PauseTopicAt sets the failing offset as a resume floor in the
			// same critical section as the pause, so a concurrent ResumeTopic
			// can never miss the record. At-most-once records were committed
			// before handling and must not be replayed.
			if state.Subscription().AckMode == AckModeAtLeastOnce {
				wr.fetch.PauseTopicAt(record.Topic, result.Cause, state.Key(), record.Offset)
			} else {
				wr.fetch.PauseTopic(record.Topic, result.Cause)
			}
			continue
		}

		if result.Cause != nil {
			if lastResolved != nil && wr.registry.AdvanceStateCommitOffset(state, lastResolved) {
				wr.committer.RequestFlush()
			}
			if ctx.Err() != nil {
				// Partition is closing (rebalance revoke or shutdown); abort
				// the partition loop without failing the run so Finalize can
				// commit and the consumer keeps running.
				return
			}
			wr.run.Fail(result.Cause)
			return
		}

		if state.Subscription().AckMode == AckModeAtLeastOnce && result.Resolved {
			lastResolved = record
		}
	}

	if lastResolved != nil && wr.registry.AdvanceStateCommitOffset(state, lastResolved) {
		wr.committer.RequestFlush()
	}
}

func (wr *WorkerRunner) processBatch(
	ctx context.Context,
	state *PartitionState,
	records []*kgo.Record,
) {
	if len(records) == 0 {
		return
	}

	if wr.fetch.DropIfPaused(state.Key(), records[0].Offset) {
		return
	}

	if state.Subscription().AckMode == AckModeAtMostOnce {
		if err := wr.committer.CommitRecords(ctx, records...); err != nil {
			if ctx.Err() != nil {
				// Partition is closing (rebalance revoke or shutdown) — the
				// commit failed because of cancellation, not Kafka.
				return
			}
			wr.run.Fail(err)
			return
		}
	}

	if err := wr.acquireProcessSlot(ctx); err != nil {
		return
	}
	resolvedCount, cause, pauseTopic := wr.executor.ExecuteBatch(ctx, state.Subscription(), records, wr.dlqWriter)
	wr.releaseProcessSlot()

	if pauseTopic {
		// resolvedCount points at the failed record whenever a pause is
		// requested; clamp defensively so the log never reports offset -1.
		failedOffset := records[min(resolvedCount, len(records)-1)].Offset
		// Error level on purpose: a durably paused topic stops consuming
		// until ResumeTopic or a restart, so it must be impossible to miss
		// in an operator's log stream.
		wr.logger.ErrorContext(
			ctx,
			"kafka topic paused after retry exhaustion; topic stays paused until ResumeTopic or restart",
			"topic", records[0].Topic,
			"partition", records[0].Partition,
			"offset", failedOffset,
			"err", cause,
		)
		wr.commitResolvedPrefix(state, records, resolvedCount)
		// PauseTopicAt sets the failing batch offset as a resume floor in the
		// same critical section as the pause, so a concurrent ResumeTopic can
		// never miss the record. At-most-once records were committed before
		// handling and must not be replayed.
		if state.Subscription().AckMode == AckModeAtLeastOnce && resolvedCount < len(records) {
			wr.fetch.PauseTopicAt(records[0].Topic, cause, state.Key(), records[resolvedCount].Offset)
		} else {
			wr.fetch.PauseTopic(records[0].Topic, cause)
		}
		return
	}

	if cause != nil {
		wr.commitResolvedPrefix(state, records, resolvedCount)
		if ctx.Err() != nil {
			// Partition is closing (rebalance revoke or shutdown); abort
			// the partition loop without failing the run so Finalize can
			// commit and the consumer keeps running.
			return
		}
		wr.run.Fail(cause)
		return
	}

	wr.commitResolvedPrefix(state, records, resolvedCount)
}

// commitResolvedPrefix advances the commit offset for a successfully handled
// prefix of a batch, mirroring the single-record path's lastResolved handling.
// No-op outside at-least-once mode (at-most-once commits before processing).
func (wr *WorkerRunner) commitResolvedPrefix(
	state *PartitionState,
	records []*kgo.Record,
	resolvedCount int,
) {
	if resolvedCount <= 0 || state.Subscription().AckMode != AckModeAtLeastOnce {
		return
	}
	lastResolved := records[resolvedCount-1]
	if wr.registry.AdvanceStateCommitOffset(state, lastResolved) {
		wr.committer.RequestFlush()
	}
}

func (wr *WorkerRunner) acquireProcessSlot(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case wr.processSem <- struct{}{}:
		return nil
	}
}

func (wr *WorkerRunner) releaseProcessSlot() {
	select {
	case <-wr.processSem:
	default:
	}
}
