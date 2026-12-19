package kafka

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"go-services/library/kafka/internal/consumer"
)

// AckMode determines how the consumer acknowledges records.
type AckMode = consumer.AckMode

const (
	// AckModeAtLeastOnce ensures records are processed at least once.
	AckModeAtLeastOnce = consumer.AckModeAtLeastOnce

	// AckModeAtMostOnce ensures records are processed at most once.
	AckModeAtMostOnce = consumer.AckModeAtMostOnce
)

// DLQProducer is the narrow interface Consumer needs for dead-letter publishing.
// Client.Producer satisfies this interface.
type DLQProducer interface {
	ProduceSync(ctx context.Context, record *kgo.Record) error
}

// PauseInfo records why and when a topic was paused.
type PauseInfo = consumer.PauseInfo

// Consumer is the topic subscription and consumption API.
type Consumer struct {
	cfg          *config
	authErr      *authFailure
	kgoClient    *kgo.Client
	log          *slog.Logger
	router       *consumer.Router
	fetch        *consumer.FetchController
	runState     *consumer.RunState
	registry     *consumer.PartitionRegistry
	committer    *consumer.Committer
	dispatcher   *consumer.Dispatcher
	pollErr      *consumer.PollErrorPolicy
	seenPollErrs map[string]struct{}
}

// commitOffsetsSync wraps kgo.Client.CommitOffsetsSync's callback-based API
// into a synchronous error-returning function that satisfies consumer.OffsetClient.
func commitOffsetsSync(kcl *kgo.Client) consumer.OffsetClient {
	return consumer.OffsetClientFunc(func(ctx context.Context, offsets map[string]map[int32]kgo.EpochOffset) error {
		var commitErr error
		kcl.CommitOffsetsSync(ctx, offsets, func(
			_ *kgo.Client,
			_ *kmsg.OffsetCommitRequest,
			resp *kmsg.OffsetCommitResponse,
			err error,
		) {
			commitErr = errors.Join(err, commitResponseError(resp))
		})
		return commitErr
	})
}

// commitResponseError folds per-partition OffsetCommit response error codes
// into a single error. kgo surfaces only transport errors through the sync
// callback's error; per-partition codes (e.g. IllegalGeneration, which occur
// when a commit races a rebalance) live in the response and are documented to
// be checked by the caller.
//
// RebalanceInProgress is intentionally skipped: kgo synthesizes that code for
// partitions it filtered out of the wire request when a commit crossed a
// generation change, and at this layer it is a benign "rejoin and retry"
// signal, not a failure of the offsets we still own.
func commitResponseError(resp *kmsg.OffsetCommitResponse) error {
	if resp == nil {
		return nil
	}
	var errs []error
	for _, topic := range resp.Topics {
		for _, p := range topic.Partitions {
			if p.ErrorCode == 0 || p.ErrorCode == kerr.RebalanceInProgress.Code {
				continue
			}
			errs = append(errs, fmt.Errorf(
				"offset commit failed for topic %q partition %d: %w",
				topic.Topic, p.Partition, kerr.ErrorForCode(p.ErrorCode),
			))
		}
	}
	return errors.Join(errs...)
}

// newConsumer creates a Consumer from the shared config, kgo client, and
// optional DLQ producer. authErr carries broker authentication failures
// observed by the client's connect hook into the run lifecycle.
func newConsumer(
	cfg *config,
	kgoClient *kgo.Client,
	dlqProducer DLQProducer,
	authErr *authFailure,
) (*Consumer, error) {
	logger := cfg.logger

	router := consumer.NewRouter(kgoClient.AddConsumeTopics)
	fetch := consumer.NewFetchController(time.Now, kgoClient)
	runState := consumer.NewRunState()

	registry := consumer.NewPartitionRegistry(logger)
	committer := consumer.NewCommitter(
		registry,
		commitOffsetsSync(kgoClient),
		consumer.CommitConfig{
			FlushInterval:    cfg.flushInterval,
			DebounceInterval: cfg.debounceInterval,
		},
	)

	pollErr := consumer.NewPollErrorPolicy(time.Now, cfg.unknownTopicGrace)

	executor := consumer.NewRecordExecutor(logger)

	dlqWriter := func(ctx context.Context, record *kgo.Record) error {
		if dlqProducer != nil {
			return dlqProducer.ProduceSync(ctx, record)
		}
		return fmt.Errorf("dlq publishing requires a producer-enabled client")
	}

	capacityCh := make(chan struct{}, 1)

	workerRunner := consumer.NewWorkerRunner(
		logger,
		runState,
		committer,
		executor,
		registry,
		fetch,
		cfg.workers,
		capacityCh,
		dlqWriter,
	)

	dispatcher := consumer.NewDispatcher(
		router,
		fetch,
		registry,
		workerRunner.Start,
		cfg.queueCapacity,
		capacityCh,
	)
	dispatcher.SetCapacityTimeout(cfg.dispatchTimeout)

	subs := make([]Subscription, 0, len(cfg.subscriptions))
	for _, sub := range cfg.subscriptions {
		subs = append(subs, sub)
	}
	if len(subs) > 0 {
		if err := router.RegisterQuietBatch(subs); err != nil {
			return nil, fmt.Errorf("subscription init: %w", err)
		}
	}

	return &Consumer{
		cfg:          cfg,
		authErr:      authErr,
		kgoClient:    kgoClient,
		log:          logger,
		router:       router,
		fetch:        fetch,
		runState:     runState,
		registry:     registry,
		committer:    committer,
		dispatcher:   dispatcher,
		pollErr:      pollErr,
		seenPollErrs: nil,
	}, nil
}

// errClientClosed is returned by runDispatch when the underlying kgo client
// was closed (Client.Close) while Run was active. Run converts it into a clean
// end signal with an info log: no commit is possible against a closed client,
// and attempting one would surface a spurious shutdown error.
var errClientClosed = errors.New("consumer client closed")

// resolveRunError maps shutdown outcomes to the Run return value.
//
// The documented Run contract: a non-nil error means a problem (fatal handler
// error, caller context cancellation, or a shutdown/commit failure); nil
// uniquely means the underlying kgo client was closed externally
// (Client.Close). A fatal error whose root cause is kgo.ErrClientClosed
// (e.g. a periodic/debounced commit that was in flight when the client
// closed) is that same clean-close signal, not a consumer failure — the
// commit could not have succeeded against a closed client.
func resolveRunError(
	fatalErr error,
	dispatchErr error,
	ctx context.Context,
	log *slog.Logger,
) error {
	switch {
	case fatalErr != nil:
		if errors.Is(fatalErr, kgo.ErrClientClosed) {
			log.InfoContext(ctx, "consumer stopped: client closed while running")
			return nil
		}
		return fatalErr
	case errors.Is(dispatchErr, errClientClosed):
		log.InfoContext(ctx, "consumer stopped: client closed while running")
		return nil
	case dispatchErr == nil || errors.Is(dispatchErr, context.Canceled):
		return ctx.Err()
	default:
		return dispatchErr
	}
}

// AddSubscription registers a new topic subscription.
func (c *Consumer) AddSubscription(subscription Subscription) error {
	normalized, err := subscription.Normalize()
	if err != nil {
		return err
	}
	return c.router.Register(normalized)
}

// AddTopic registers a single-record handler using the default ack mode.
func (c *Consumer) AddTopic(topic string, handler Handler) error {
	return c.AddSubscription(newDefaultSubscription(topic, handler, c.cfg.defaultAckMode))
}

// AddBatchTopic registers a batch handler using the default ack mode.
func (c *Consumer) AddBatchTopic(topic string, handler BatchHandler) error {
	return c.AddSubscription(newDefaultBatchSubscription(topic, handler, c.cfg.defaultAckMode))
}

// PausedTopics returns a copy of the topics currently paused after retry
// exhaustion or DLQ failure, keyed by topic. The caller may modify the map.
func (c *Consumer) PausedTopics() map[string]PauseInfo {
	return maps.Clone(c.fetch.PausedTopics())
}

// ResumeTopic clears a durable retry-exhaustion pause and resumes fetching the
// topic. Each owned partition with an unresolved or dropped offset is first
// sought back to the earliest such offset, so the record whose failure paused
// the topic (and any records skipped while it was paused) is retried.
// Reprocessing is at-least-once: records after the last commit may be delivered
// again. It is safe to call from any goroutine and returns true when a pause was
// removed.
//
// The seek is best-effort: if a partition is revoked or re-assigned
// concurrently, kgo drops the seek and that partition restarts from its
// committed offset (at or before the failed record). The durable pause and its
// dropped-offset floors survive a Run restart within the same Consumer, so a
// resumed run still retries the record that caused the pause. The seek also
// briefly restarts kgo's consumer session, so avoid calling this on a hot path.
// If another partition fails concurrently, the topic may be paused again
// immediately after a successful resume.
func (c *Consumer) ResumeTopic(topic string) bool {
	if !c.fetch.IsTopicPaused(topic) {
		return false
	}

	states := c.registry.StatesForTopic(topic)
	offsets := make(map[string]map[int32]kgo.EpochOffset)
	for _, state := range states {
		next, ok := state.NextOffset()
		if !ok {
			continue
		}
		if offsets[topic] == nil {
			offsets[topic] = make(map[int32]kgo.EpochOffset)
		}
		// The next record's leader epoch is unknown; -1 disables kgo's
		// truncation check, which is the safe choice when rewinding.
		offsets[topic][state.Key().Partition] = kgo.EpochOffset{Epoch: -1, Offset: next.Offset}
	}

	return c.fetch.ResumeTopic(topic, offsets)
}

// Run starts the consumer loop.
//
// Return contract: a non-nil error means a problem (fatal handler error,
// caller context cancellation, or a shutdown/commit failure). A nil return
// uniquely means the underlying kgo client was closed externally
// (Client.Close) while the consumer was running; a clean stop is logged as
// "consumer stopped: client closed while running".
func (c *Consumer) Run(ctx context.Context) error {
	if c.kgoClient == nil {
		return fmt.Errorf("consumer client is not initialized")
	}

	runCtx, err := c.runState.Begin()
	if err != nil {
		return err
	}

	pollCtx, stopPolling := mergeRunContexts(ctx, runCtx)
	defer stopPolling()

	// Start commit loop.
	c.runState.Go(func() {
		if commitErr := c.committer.Run(runCtx); commitErr != nil {
			c.runState.Fail(commitErr)
		}
	})

	// Escalate non-retriable broker authentication failures. They surface on
	// the connection path (bad credentials, unsupported mechanism), never as a
	// fetch error, and kgo would otherwise retry the connection forever. Failing
	// the run cancels pollCtx so the poll loop wakes up and returns the cause.
	if c.authErr != nil && c.cfg.auth != nil {
		c.runState.Go(func() {
			select {
			case <-c.authErr.Done():
				c.runState.Fail(c.authErr.Err())
			case <-runCtx.Done():
			}
		})
	}

	// Dispatch loop.
	err = c.runDispatch(pollCtx)
	clientClosed := errors.Is(err, errClientClosed)

	// Shut down all partition workers unconditionally so that Wait() can
	// complete even when a fatal error has been recorded.
	states := c.registry.BeginClosingAll()
	// Drop any records buffered in the dispatcher: the consumers of those
	// partitions are closing and the records stay uncommitted for replay.
	c.dispatcher.Clear()
	if !clientClosed {
		// Resume every backpressure-paused partition so a Consumer that is
		// restarted via Run does not inherit a sticky kgo partition pause.
		// When the client was closed externally we skip this: kgo has already
		// torn down its fetchers and this Consumer cannot run again, so the
		// stale pause state is inert.
		c.fetch.ForgetAllPartitions()
	}

	if runErr := c.runState.Err(); runErr == nil && !clientClosed {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), c.cfg.shutdownTimeout)
		defer cancel()
		if shutdownErr := c.committer.Finalize(
			shutdownCtx,
			states,
			"failed to commit processed offsets on shutdown",
		); shutdownErr != nil {
			if err == nil {
				err = shutdownErr
			}
		}
	} else {
		// Skip the final commit when the client was closed externally: the
		// commit is guaranteed to fail against a closed client, and the
		// failure would otherwise surface as a spurious shutdown error.
		c.registry.Cleanup(states)
	}

	c.runState.Stop()

	// Bound the worker wait with the shutdown timeout. Finalize honors the
	// timeout, but a handler that ignores context cancellation can pin a
	// partition worker forever, and an unbounded wait would hang Run
	// regardless. On timeout the consumer is left in an unusable state
	// (no Reset), so it cannot be recycled.
	if !c.waitForWorkersToStop(ctx) {
		if cause := c.runState.Err(); cause != nil {
			return fmt.Errorf(
				"consumer shutdown exceeded %s while handling fatal error: %w; consumer left in unusable state",
				c.cfg.shutdownTimeout,
				cause,
			)
		}
		return fmt.Errorf("consumer shutdown exceeded %s; consumer left in unusable state", c.cfg.shutdownTimeout)
	}

	fatalErr := c.runState.Err()
	c.runState.Reset()

	return resolveRunError(fatalErr, err, ctx, c.log)
}

// waitForWorkersToStop waits for all pipeline goroutines to stop, bounded by
// the configured shutdown timeout. Returns true when all goroutines exited;
// false when the timeout elapsed first (the remaining goroutines are
// abandoned and logged as an error).
func (c *Consumer) waitForWorkersToStop(ctx context.Context) bool {
	timer := time.NewTimer(c.cfg.shutdownTimeout)
	defer timer.Stop()

	select {
	case <-c.runState.Done():
		return true
	case <-timer.C:
		c.log.ErrorContext(
			ctx,
			"consumer shutdown exceeded shutdownTimeout; abandoning pipeline goroutines",
			"timeout", c.cfg.shutdownTimeout,
		)
		return false
	}
}

// carryPollInterval bounds how long the poll loop blocks while the dispatcher
// still holds records that did not fit into partition queues. Polling with this
// deadline keeps the carried records moving and, more importantly, returns
// control to AllowRebalance long before the consumer group's rebalance timeout.
const carryPollInterval = 100 * time.Millisecond

func (c *Consumer) runDispatch(ctx context.Context) error {
	cl := c.kgoClient
	maxRecords := c.cfg.fetchMaxRecords
	for {
		fetchCtx, cancelFetch := c.pollContext(ctx)
		fetches := cl.PollRecords(fetchCtx, maxRecords)
		carryWindowElapsed := errors.Is(fetchCtx.Err(), context.DeadlineExceeded)
		cancelFetch()

		if fetches.IsClientClosed() {
			return errClientClosed
		}

		// Dispatch before inspecting the error: a poll can return buffered
		// records together with a deadline error, and those records must not
		// be dropped on the floor. Dispatch also has to run when the poll
		// returned nothing but records are still carried from an earlier pass
		// — otherwise a saturated partition followed by a quiet topic would
		// strand those records until shutdown.
		records := fetches.Records()
		if len(records) > 0 || c.dispatcher.HasPending() {
			if err := c.dispatcher.Dispatch(ctx, c.runState.Context(), records); err != nil {
				return err
			}
		}
		cl.AllowRebalance()

		pollErr := fetches.Err()
		if pollErr == nil {
			// A clean poll means any pending unknown-topic window is over.
			c.pollErr.Reset()
			c.seenPollErrs = nil
			continue
		}
		if ctx.Err() != nil {
			return nil
		}
		// A fatal error recorded elsewhere (for example a broker
		// authentication failure) cancelled the run; let Run report it.
		if c.runState.Err() != nil {
			return nil
		}

		// Classify before the carry-window shortcut: a fatal error must not
		// hide behind our own 100ms poll deadline.
		if fatal := c.fatalPollError(fetches.Errors()); fatal != nil {
			return fmt.Errorf("fatal kafka poll error: %w", fatal)
		}
		if carryWindowElapsed {
			// Our own short poll window expired while buffered records are
			// still waiting for capacity. It carries no information about
			// broker state, so it must not reset the unknown-topic window.
			continue
		}
		c.notePollErrors(fetches.Errors())
		c.logPollError(ctx, pollErr)
	}
}

// pollContext returns the context for the next poll. While the dispatcher holds
// records that could not be enqueued yet, it uses a short deadline so those
// records are retried promptly instead of waiting for the next broker fetch.
func (c *Consumer) pollContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if !c.dispatcher.HasPending() {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, carryPollInterval)
}

// fatalPollError classifies a poll's errors and returns the first one whose
// verdict is fatal. Every error in the set is classified (advancing the
// unknown-topic window) so a fatal code cannot hide behind a retriable one.
func (c *Consumer) fatalPollError(fetchErrors []kgo.FetchError) error {
	var fatal error
	for _, fetchErr := range fetchErrors {
		if c.pollErr.Classify(fetchErr.Err) == consumer.PollErrorFatal && fatal == nil {
			fatal = fetchErr.Err
		}
	}
	return fatal
}

// notePollErrors clears the unknown-topic grace window unless this poll still
// reports an unknown-topic error: an unrelated persistent error must not keep
// an old window alive, and a topic that reappears starts a fresh one.
func (c *Consumer) notePollErrors(fetchErrors []kgo.FetchError) {
	for _, fetchErr := range fetchErrors {
		if consumer.IsUnknownTopicError(fetchErr.Err) {
			return
		}
	}
	c.pollErr.Reset()
}

// logPollError logs each distinct retriable poll error once. kgo reports
// retriable errors on every poll (leader elections, unavailable topics), so
// repeating the same message would flood the log without adding information.
// Alternating errors are also deduplicated; the set resets on a clean poll.
func (c *Consumer) logPollError(ctx context.Context, err error) {
	message := err.Error()
	if c.seenPollErrs == nil {
		c.seenPollErrs = make(map[string]struct{}, 4)
	}
	if _, seen := c.seenPollErrs[message]; seen {
		return
	}
	c.seenPollErrs[message] = struct{}{}
	c.log.WarnContext(ctx, "kafka poll error", "err", err)
}

// onPartitionsRevoked handles partition revocation.
func (c *Consumer) onPartitionsRevoked(
	ctx context.Context,
	_ *kgo.Client,
	partitions map[string][]int32,
) {
	if len(partitions) == 0 {
		return
	}

	// Order matters: BeginClosing flips Accepting=false first, so a worker
	// Reconcile racing this revoke cannot re-pause the partition after the
	// controller forgets it. ForgetPartitions then clears the desired state
	// and unconditionally resumes kgo's sticky partition pause set. kgo's
	// pause set only changes via the public Pause*/Resume* methods, so a
	// leftover backpressure pause would otherwise silently starve a
	// re-assigned partition.
	states := c.registry.BeginClosing(partitions)
	c.fetch.ForgetPartitions(partitions)
	// Buffered records for revoked partitions must never be enqueued: the
	// consumer no longer owns them and a late commit would be rejected (or
	// worse, rewind another member's progress).
	c.dispatcher.Forget(partitions)

	// The rebalance hook's context is the client's context with no deadline,
	// so bound the drain + final commit ourselves: draining past the group's
	// rebalance timeout gets this member kicked and stalls the whole group's
	// rebalance. A bounded timeout converts that hang into runState.Fail and
	// a restart, mirroring the graceful-shutdown path. Deriving from the
	// hook context (not context.Background) preserves the existing
	// "callback context cancellation aborts the revoke" semantics.
	revokeCtx, cancel := context.WithTimeout(ctx, c.cfg.shutdownTimeout)
	defer cancel()

	if err := c.committer.Finalize(revokeCtx, states, "failed to commit processed offsets on revoke"); err != nil {
		c.log.ErrorContext(ctx, "failed to commit processed offsets on revoke", "err", err)
		c.runState.Fail(err)
	}
}

// onPartitionsLost handles lost partitions by dropping in-memory commit progress.
func (c *Consumer) onPartitionsLost(
	ctx context.Context,
	partitions map[string][]int32,
) {
	c.log.WarnContext(ctx, "partitions lost; dropping in-memory commit progress", "partitions", partitions)
	c.registry.DropLost(partitions)
	c.dispatcher.Forget(partitions)
	// DropLost already closed the states (Accepting=false); now clear the
	// desired state and unconditionally resume, or a later re-assignment
	// would silently starve the partitions on kgo's sticky pause set.
	c.fetch.ForgetPartitions(partitions)
}

// mergeRunContexts combines the parent context with the run context so that
// cancellation of either stops the poll loop.
func mergeRunContexts(parent, run context.Context) (context.Context, context.CancelFunc) {
	mergedCtx, mergedCancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-parent.Done():
			mergedCancel()
		case <-run.Done():
			mergedCancel()
		case <-mergedCtx.Done():
		}
	}()
	return mergedCtx, mergedCancel
}
