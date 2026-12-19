// Package kafka provides a thin application-facing wrapper around franz-go for
// Kafka producers and consumers.
//
// The package centers on New, which creates a shared Client exposing both
// Consumer and Producer capabilities on top of a single franz-go client. That
// shared client owns the broker connections, topic subscriptions, and manual
// offset commit coordination; calling Client.Close shuts down both sides.
//
// # Consuming
//
// Register topic handlers up front with WithSubscription, WithTopic, or
// WithBatchTopic, or add them later with Consumer.AddSubscription,
// Consumer.AddTopic, or Consumer.AddBatchTopic. Consumer.Run polls records,
// routes them by topic, and processes each topic-partition sequentially while
// still allowing different partitions to run concurrently. Batch handlers
// receive the dequeued slice for a topic-partition and can report the first
// failed index for partial progress. WithWorkers sets the global
// handler-invocation concurrency limit across those per-partition runners.
//
// # Startup offsets
//
// Where consumption starts is owned by franz-go, whose default reset offset is
// AtStart (Kafka's "earliest"). A brand-new consumer group id, or one whose
// committed offsets expired past retention, therefore replays the whole topic.
// Set WithConsumeResetOffset explicitly when a deployment must not replay
// history:
//
//	kafka.WithConsumeResetOffset(kgo.NewOffset().AtEnd())
//
// # Configuration errors
//
// Options validate their input and return errors; New never panics for a bad
// configuration. Missing brokers, an empty group id, an invalid subscription,
// a duplicate topic, or a nil TLS config all surface as a New error.
//
// # Poll errors
//
// Consumer.Run returns an error for poll failures that retrying cannot fix:
// group/topic/cluster authorization failures, an invalid or unknown group id,
// and an invalid topic. The client enables franz-go's KeepRetryableFetchErrors
// so retriable fetch errors reach this package instead of being swallowed;
// UNKNOWN_TOPIC_OR_PARTITION is then tolerated for WithUnknownTopicGracePeriod
// (default one minute) so a consumer that starts before its topic is created
// still works, after which the run fails so a misspelled topic cannot hide
// behind warnings. Other poll errors are logged (deduplicated) and retried.
//
// SASL authentication failures happen on the broker connection path, before any
// poll, and kgo would retry the connection forever. A broker-connect hook
// watches for non-retriable authentication errors and fails the run, so a wrong
// password surfaces as a Run error instead of an apparently idle consumer.
//
// Delivery guarantees are controlled per subscription:
//
//   - AckModeAtLeastOnce commits after a record is handled successfully, which
//     can replay a record after failures but avoids acknowledging work that did
//     not finish.
//   - AckModeAtMostOnce commits before the handler runs, which avoids replay at
//     the cost of potentially losing a record if processing fails afterward.
//
// # Failure handling
//
// Subscription.FailurePolicy controls retries and what happens after retries
// are exhausted. A subscription can pause the topic and leave the failed record
// uncommitted, commit past the record, or publish it to a dead-letter topic and
// commit only after the dead-letter publish succeeds. A paused topic is visible
// through Consumer.PausedTopics and can be recovered without restarting the
// process with Consumer.ResumeTopic. Resume seeks each affected partition back
// to its first unresolved (or first skipped) offset, so the record that paused
// the topic and any records skipped while it was paused are retried;
// reprocessing is at-least-once, so records after the last commit may be
// delivered again.
//
// The default policy (no explicit FailurePolicy, no DLQ) makes a single handler
// error pause the topic indefinitely rather than discard data. That is safe but
// operationally significant: the topic consumes nothing until ResumeTopic or a
// restart, so the pause is logged at Error level with the topic, partition and
// failing offset. Alert on it — the package does not emit metrics.
//
// Dead-letter records keep the user headers and the original event timestamp.
// This package's own dead-letter metadata (dlq-original-topic,
// dlq-original-partition, dlq-original-offset, dlq-attempts, dlq-error) is
// replaced, so it never stacks across hops; any other header, including a user
// header that happens to start with "dlq-", is preserved.
//
// # Backpressure
//
// Each topic-partition has a bounded record queue (configurable via
// WithQueueCapacity). When a queue fills to its high watermark, FetchController
// pauses fetching from that partition; fetching resumes automatically when the
// queue drains below the low watermark, providing hysteresis against rapid
// pause/resume cycles. FetchController is the single owner of every fetch
// pause/resume call. Use WithShutdownTimeout to control how long graceful
// shutdown waits for drain + final commit.
//
// Dispatch is bounded by WithDispatchTimeout (default 5 seconds). Records that
// do not fit in the partition queues are held by the dispatcher and enqueued on
// a later pass, so a saturated pipeline cannot park the poll loop inside a
// dispatch and hold kgo's rebalance block past the consumer group's rebalance
// timeout. Records are never dropped by this path: they stay buffered until a
// worker frees capacity, and uncommitted records are replayed after a rebalance.
//
// # Producing
//
// Use Client.Producer to send records asynchronously with Produce or
// synchronously with ProduceSync. Producer and consumer capabilities share the
// same underlying Kafka client, so applications only need one package-level
// setup path for authentication, broker discovery, and franz-go options.
//
// Client.Close flushes buffered produce records before closing, bounded by
// WithCloseFlushTimeout (default 5 seconds), so a deferred Close does not
// silently drop asynchronous Produce calls. Use Client.CloseContext to supply
// your own deadline and receive the flush error. Use WithTLS for TLS-only
// listeners (SASL_SSL): WithAuth configures SASL only.
//
// # Example
//
//	client, err := kafka.New(
//		[]string{"localhost:9092"},
//		"user-events",
//		kafka.WithTopic("users.created", handleUserCreated),
//		kafka.WithWorkers(32),
//	)
//	if err != nil {
//		return err
//	}
//	defer client.Close()
//
//	go func() {
//		_ = client.Consumer.Run(ctx)
//	}()
//
//	return client.Producer.ProduceSync(ctx, &kgo.Record{
//		Topic: "users.created",
//		Key:   []byte("123"),
//		Value: []byte(`{"id":"123"}`),
//	})
package kafka
