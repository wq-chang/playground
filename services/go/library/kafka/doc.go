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
// # Producing
//
// Use Client.Producer to send records asynchronously with Produce or
// synchronously with ProduceSync. Producer and consumer capabilities share the
// same underlying Kafka client, so applications only need one package-level
// setup path for authentication, broker discovery, and franz-go options.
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
