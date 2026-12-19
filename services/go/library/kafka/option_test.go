package kafka

import (
	"context"
	"crypto/tls"
	"errors"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"

	"go-services/library/assert"
	"go-services/library/kafka/internal/consumer"
	"go-services/library/require"
)

func newTestClient(t *testing.T, opts ...Option) *Client {
	t.Helper()

	client, err := New([]string{"localhost:9092"}, "test-group", opts...)
	require.NoError(t, err, "New should succeed")
	t.Cleanup(client.Close)

	return client
}

func lookupSubscription(t *testing.T, c *Client, topic string) Subscription {
	t.Helper()

	sub, ok := c.Consumer.router.Lookup(topic)
	require.True(t, ok, "topic %q should be registered", topic)

	return sub
}

func noopHandler(context.Context, *kgo.Record) error { return nil }

func TestNew_RejectsEmptyBrokers(t *testing.T) {
	client, err := New(nil, "group")
	assert.Nil(t, client, "no client on error")
	require.Error(t, err, "empty brokers should be rejected")
	assert.ErrorContains(t, err, "broker", "error should name the missing broker list")
}

func TestNew_RejectsEmptyGroupID(t *testing.T) {
	client, err := New([]string{"localhost:9092"}, "")
	assert.Nil(t, client, "no client on error")
	require.Error(t, err, "empty group id should be rejected")
	assert.ErrorContains(t, err, "group id", "error should name the group id")
}

func TestNew_InvalidSubscriptionReturnsError(t *testing.T) {
	client, err := New([]string{"localhost:9092"}, "group", WithSubscription(Subscription{
		Topic:         "",
		Handler:       noopHandler,
		BatchHandler:  nil,
		FailurePolicy: FailurePolicy{},
		AckMode:       AckModeAtLeastOnce,
	}))
	assert.Nil(t, client, "no client on error")
	require.Error(t, err, "invalid subscription should be rejected")
	assert.ErrorContains(t, err, "topic must not be empty", "error should explain the problem")
}

func TestNew_DuplicateTopicReturnsError(t *testing.T) {
	client, err := New(
		[]string{"localhost:9092"},
		"group",
		WithTopic("dup", noopHandler),
		WithTopic("dup", noopHandler),
	)
	assert.Nil(t, client, "no client on error")
	require.Error(t, err, "duplicate topic should be rejected")
	assert.ErrorContains(t, err, "already registered", "error should explain the duplicate")
}

func TestNew_DuplicateAcrossOptionKindsReturnsError(t *testing.T) {
	client, err := New(
		[]string{"localhost:9092"},
		"group",
		WithSubscription(newDefaultSubscription("dup", noopHandler, AckModeAtLeastOnce)),
		WithTopic("dup", noopHandler),
	)
	assert.Nil(t, client, "no client on error")
	require.Error(t, err, "duplicate across WithSubscription and WithTopic should be rejected")
}

func TestNew_NilOptionIgnored(t *testing.T) {
	client := newTestClient(t, nil, WithTopic("t", noopHandler))
	assert.NotNil(t, client, "client should be created")
	assert.Equal(t, len(client.Consumer.router.Snapshot()), 1, "one topic registered")
}

// TestNew_AckModeOrderIndependence pins the fix for the old footgun where
// WithTopic captured cfg.defaultAckMode at option-apply time, silently ignoring
// a WithAckMode declared after it.
func TestNew_AckModeOrderIndependence(t *testing.T) {
	noopBatchHandler := func(context.Context, []*kgo.Record) BatchResult { return BatchResult{Err: nil, FailedAt: 0} }

	tests := map[string][]Option{
		"ack mode before topic": {
			WithAckMode(AckModeAtMostOnce),
			WithTopic("t", noopHandler),
		},
		"ack mode after topic": {
			WithTopic("t", noopHandler),
			WithAckMode(AckModeAtMostOnce),
		},
		"ack mode before batch topic": {
			WithAckMode(AckModeAtMostOnce),
			WithBatchTopic("t", noopBatchHandler),
		},
		"ack mode after batch topic": {
			WithBatchTopic("t", noopBatchHandler),
			WithAckMode(AckModeAtMostOnce),
		},
	}

	for name, opts := range tests {
		t.Run(name, func(t *testing.T) {
			client := newTestClient(t, opts...)
			sub := lookupSubscription(t, client, "t")
			assert.Equal(t, sub.AckMode, AckModeAtMostOnce, "ack mode must apply regardless of order")
		})
	}
}

func TestNew_ExplicitSubscriptionAckModeWins(t *testing.T) {
	client := newTestClient(t,
		WithAckMode(AckModeAtMostOnce),
		WithSubscription(newDefaultSubscription("t", noopHandler, AckModeAtLeastOnce)),
	)
	sub := lookupSubscription(t, client, "t")
	assert.Equal(t, sub.AckMode, AckModeAtLeastOnce, "explicit subscription ack mode must not be overridden")
}

func TestNew_TLSOption(t *testing.T) {
	client := newTestClient(t, WithTLS(&tls.Config{MinVersion: tls.VersionTLS12}))
	assert.NotNil(t, client, "client should accept a TLS config")

	broken, err := New([]string{"localhost:9092"}, "group", WithTLS(nil))
	assert.Nil(t, broken, "no client for nil TLS config")
	require.Error(t, err, "nil TLS config should be rejected")
	assert.ErrorContains(t, err, "tls", "error should mention TLS")
}

func TestNew_ConsumeResetOffsetAccepted(t *testing.T) {
	client := newTestClient(t,
		WithConsumeResetOffset(kgo.NewOffset().AtEnd()),
		WithTopic("t", noopHandler),
	)
	assert.NotNil(t, client, "client should accept a reset offset")
}

func TestNew_TimingOptionsIgnoreNonPositive(t *testing.T) {
	cfg := newConfig([]string{"localhost:9092"}, "group")
	require.NoError(t, WithDispatchTimeout(0)(cfg), "zero dispatch timeout applies")
	assert.Equal(t, cfg.dispatchTimeout, 5*time.Second, "zero keeps the default")

	require.NoError(t, WithDispatchTimeout(2*time.Second)(cfg), "positive dispatch timeout applies")
	assert.Equal(t, cfg.dispatchTimeout, 2*time.Second, "positive value overrides")

	require.NoError(t, WithCloseFlushTimeout(-1)(cfg), "negative close timeout applies")
	assert.Equal(t, cfg.closeFlushTimeout, 5*time.Second, "negative keeps the default")
}

func TestNew_UnknownTopicGraceAcceptsNonPositive(t *testing.T) {
	cfg := newConfig([]string{"localhost:9092"}, "group")
	require.NoError(t, WithUnknownTopicGracePeriod(0)(cfg), "zero should be accepted")
	assert.Equal(t, cfg.unknownTopicGrace, time.Duration(0), "zero disables escalation")
}

// TestConsumer_InspectPollErrors covers the plumbing from the poll loop's
// fatal classification into the run error.
func TestConsumer_FatalPollError(t *testing.T) {
	c := newTestClient(t, WithTopic("t", noopHandler)).Consumer

	// A configuration error is fatal immediately.
	fatal := c.fatalPollError([]kgo.FetchError{
		{Topic: "t", Partition: 0, Err: kerr.GroupAuthorizationFailed},
	})
	require.Error(t, fatal, "authorization failure must be fatal")
	assert.ErrorIs(t, fatal, kerr.GroupAuthorizationFailed, "fatal error should be preserved")

	// A transient error is not fatal.
	transient := c.fatalPollError([]kgo.FetchError{
		{Topic: "t", Partition: 0, Err: kerr.NotLeaderForPartition},
	})
	assert.Nil(t, transient, "transient error must stay retriable")

	// A fatal error must not be masked by a transient one reported first.
	mixed := c.fatalPollError([]kgo.FetchError{
		{Topic: "t", Partition: 0, Err: kerr.LeaderNotAvailable},
		{Topic: "t", Partition: 1, Err: kerr.SaslAuthenticationFailed},
	})
	require.Error(t, mixed, "fatal error in the set must be detected")
	assert.ErrorIs(t, mixed, kerr.SaslAuthenticationFailed, "the fatal error is returned")

	// A fatal code joined *after* a retriable one in the same error tree must
	// still be found: errors.As alone would stop at the first kerr.
	joined := c.fatalPollError([]kgo.FetchError{
		{Topic: "t", Partition: 0, Err: errors.Join(kerr.LeaderNotAvailable, kerr.TopicAuthorizationFailed)},
	})
	require.Error(t, joined, "joined fatal code must be detected")
	assert.ErrorIs(t, joined, kerr.TopicAuthorizationFailed, "joined fatal error is returned")
}

func TestConsumer_FatalPollError_UnknownTopicGrace(t *testing.T) {
	c := newTestClient(t, WithTopic("t", noopHandler)).Consumer

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.pollErr = consumer.NewPollErrorPolicy(func() time.Time { return now }, time.Minute)

	errs := []kgo.FetchError{{Topic: "missing", Partition: 0, Err: kerr.UnknownTopicOrPartition}}
	assert.Nil(t, c.fatalPollError(errs), "inside grace the error stays retriable")

	now = now.Add(time.Minute)
	fatal := c.fatalPollError(errs)
	require.Error(t, fatal, "after grace the error becomes fatal")
	assert.ErrorIs(t, fatal, kerr.UnknownTopicOrPartition, "unknown topic error preserved")
}

// TestConsumer_PollErrorWindowReset pins that an unrelated persistent error
// clears an old unknown-topic window, otherwise a later genuine startup race
// would escalate instantly.
func TestConsumer_PollErrorWindowReset(t *testing.T) {
	c := newTestClient(t, WithTopic("t", noopHandler)).Consumer

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.pollErr = consumer.NewPollErrorPolicy(func() time.Time { return now }, time.Minute)

	// Start the window at 30s of a 60s grace.
	now = now.Add(30 * time.Second)
	assert.Nil(t, c.fatalPollError([]kgo.FetchError{
		{Topic: "missing", Partition: 0, Err: kerr.UnknownTopicOrPartition},
	}), "first sighting is retriable")
	c.notePollErrors([]kgo.FetchError{
		{Topic: "missing", Partition: 0, Err: kerr.UnknownTopicOrPartition},
	})

	// A poll that reports only an unrelated error must clear the window.
	c.notePollErrors([]kgo.FetchError{
		{Topic: "t", Partition: 0, Err: kerr.LeaderNotAvailable},
	})

	// The next unknown-topic sighting gets a fresh full grace period.
	now = now.Add(40 * time.Second)
	assert.Nil(t, c.fatalPollError([]kgo.FetchError{
		{Topic: "missing", Partition: 0, Err: kerr.UnknownTopicOrPartition},
	}), "window restarted, still inside grace")

	now = now.Add(time.Minute)
	fatal := c.fatalPollError([]kgo.FetchError{
		{Topic: "missing", Partition: 0, Err: kerr.UnknownTopicOrPartition},
	})
	require.Error(t, fatal, "grace elapsed on the restarted window")
}

func TestClient_CloseFlushesAndIsIdempotent(t *testing.T) {
	// Port 1 is never a Kafka broker: the flush cannot succeed, so the bound
	// is what is being tested rather than whatever happens to listen locally.
	client, err := New(
		[]string{"127.0.0.1:1"},
		"test-group",
		WithCloseFlushTimeout(20*time.Millisecond),
	)
	require.NoError(t, err, "New should succeed")

	// Buffer a record against an unreachable broker: the flush cannot complete,
	// so Close must give up at the configured timeout instead of hanging.
	client.Producer.Produce(context.Background(), &kgo.Record{Topic: "t", Value: []byte("v")}, nil)

	start := time.Now()
	client.Close()
	elapsed := time.Since(start)
	assert.Less(t, elapsed, 2*time.Second, "Close must honor the flush timeout")

	// Second close must be a no-op and must not panic.
	client.Close()
}

func TestClient_CloseContextReportsFlushError(t *testing.T) {
	client, err := New(
		[]string{"127.0.0.1:1"},
		"test-group",
		WithCloseFlushTimeout(time.Minute),
	)
	require.NoError(t, err, "New should succeed")
	defer client.Close()

	client.Producer.Produce(context.Background(), &kgo.Record{Topic: "t", Value: []byte("v")}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	err = client.CloseContext(ctx)
	require.Error(t, err, "unflushed records should surface as an error")
	assert.ErrorIs(t, err, context.DeadlineExceeded, "flush should surface the deadline")
}
