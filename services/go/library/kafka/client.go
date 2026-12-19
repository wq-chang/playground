package kafka

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"github.com/twmb/franz-go/pkg/sasl/scram"
)

// AuthMechanism represents the SASL authentication mechanism.
type AuthMechanism string

const (
	// AuthMechanismPlain uses SASL/PLAIN authentication.
	AuthMechanismPlain AuthMechanism = "PLAIN"
	// AuthMechanismScram256 uses SASL/SCRAM-SHA-256 authentication.
	AuthMechanismScram256 AuthMechanism = "SCRAM-SHA-256"
	// AuthMechanismScram512 uses SASL/SCRAM-SHA-512 authentication.
	AuthMechanismScram512 AuthMechanism = "SCRAM-SHA-512"
)

// Client owns the shared franz-go client and exposes the consumer and producer
// capability wrappers that operate on it.
//
// Close flushes buffered produce records (bounded by WithCloseFlushTimeout)
// before shutting the client down, so a deferred Close does not silently drop
// asynchronous Produce calls. Use CloseContext to supply your own deadline.
type Client struct {
	// Consumer exposes the package's topic subscription and consumption APIs.
	Consumer *Consumer
	// Producer exposes the package's record publishing APIs.
	Producer          *Producer
	log               *slog.Logger
	kgoClient         *kgo.Client
	closeErr          error
	closeFlushTimeout time.Duration
	closeOnce         sync.Once
}

// Close flushes buffered produce records and closes the shared franz-go client
// used by both Consumer and Producer. The flush is bounded by
// WithCloseFlushTimeout; a flush failure is logged because Close cannot return
// it. It is safe to call more than once, and safe to call concurrently.
func (c *Client) Close() {
	if c == nil {
		return
	}
	if err := c.CloseContext(context.Background()); err != nil && c.log != nil {
		c.log.Warn("kafka client close: producer flush failed", "err", err)
	}
}

// CloseContext behaves like Close but returns the producer flush error and
// honors the caller's deadline (further bounded by WithCloseFlushTimeout).
// Buffered records whose flush fails are discarded when the client closes.
func (c *Client) CloseContext(ctx context.Context) error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		if c.kgoClient == nil {
			return
		}
		flushCtx, cancel := context.WithTimeout(ctx, c.closeFlushTimeout)
		defer cancel()
		c.closeErr = c.kgoClient.Flush(flushCtx)
		c.kgoClient.Close()
	})
	return c.closeErr
}

// New creates and initializes a Kafka client using a single shared
// kgo.Client. This is the primary entry point for the kafka package.
//
// It configures the shared client from the provided brokers, consumer group ID,
// and functional options. It handles:
//   - SASL Authentication (Plain, SCRAM-256, SCRAM-512) and optional TLS
//   - Topic routing based on registered subscriptions
//   - Package-managed manual offset commits with rebalance coordination
//
// Both Client.Consumer and Client.Producer share the same underlying TCP connections
// to the Kafka brokers, which is more resource-efficient than creating separate clients.
//
// Any topics registered through WithSubscription / WithTopic are subscribed up front
// via kgo.ConsumeTopics during client creation. Additional topics can be registered
// later through Consumer.AddSubscription / Consumer.AddTopic, which update both the
// consumer router and the franz-go runtime subscription.
//
// Invalid configuration (no brokers, empty group id, bad subscription) is
// returned as an error; options never panic.
func New(brokers []string, groupId string, opts ...Option) (*Client, error) {
	cfg := newConfig(brokers, groupId)
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(cfg); err != nil {
			return nil, fmt.Errorf("kafka option: %w", err)
		}
	}
	if err := cfg.finalize(); err != nil {
		return nil, fmt.Errorf("invalid kafka config: %w", err)
	}

	topics := slices.Collect(maps.Keys(cfg.subscriptions))
	// The broker-connect hook needs a latch that survives past client creation:
	// SASL failures happen on the connection path, before any poll.
	authErr := newAuthFailure()
	kgoOpts := []kgo.Opt{
		kgo.SeedBrokers(cfg.brokers...),
		kgo.ConsumerGroup(cfg.groupId),
		// Retriable fetch errors (notably UNKNOWN_TOPIC_OR_PARTITION) are
		// stripped by default, which would make the poll-error policy unable
		// to detect a permanently missing topic. Keep them so they reach the
		// consumer's classifier.
		kgo.KeepRetryableFetchErrors(),
		kgo.WithHooks(saslConnectHook{failure: authErr}),
	}
	if len(topics) > 0 {
		kgoOpts = append(kgoOpts, kgo.ConsumeTopics(topics...))
	}

	if cfg.auth != nil {
		var m sasl.Mechanism
		switch cfg.auth.Mechanism {
		case AuthMechanismPlain:
			m = plain.Auth{
				User: cfg.auth.Username,
				Pass: cfg.auth.Password,
			}.AsMechanism()
		case AuthMechanismScram256:
			m = scram.Auth{
				User: cfg.auth.Username,
				Pass: cfg.auth.Password,
			}.AsSha256Mechanism()
		case AuthMechanismScram512:
			m = scram.Auth{
				User: cfg.auth.Username,
				Pass: cfg.auth.Password,
			}.AsSha512Mechanism()
		default:
			return nil, fmt.Errorf("unsupported auth mechanism: %s", cfg.auth.Mechanism)
		}
		kgoOpts = append(kgoOpts, kgo.SASL(m))
	}

	kgoOpts = append(kgoOpts, cfg.kgoOpts...)

	var consumer *Consumer
	kgoOpts = append(kgoOpts,
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.OnPartitionsRevoked(func(ctx context.Context, cl *kgo.Client, partitions map[string][]int32) {
			if consumer == nil {
				return
			}
			consumer.onPartitionsRevoked(ctx, cl, partitions)
		}),
		kgo.OnPartitionsLost(func(ctx context.Context, _ *kgo.Client, partitions map[string][]int32) {
			if consumer == nil {
				return
			}
			consumer.onPartitionsLost(ctx, partitions)
		}),
	)

	kgoClient, err := kgo.NewClient(kgoOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create kgo client: %w", err)
	}

	producer := newProducer(kgoClient)

	consumer, err = newConsumer(cfg, kgoClient, producer, authErr)
	if err != nil {
		kgoClient.Close()
		return nil, fmt.Errorf("failed to initialize consumer: %w", err)
	}

	client := &Client{
		Consumer:          consumer,
		Producer:          producer,
		log:               cfg.logger,
		kgoClient:         kgoClient,
		closeErr:          nil,
		closeFlushTimeout: cfg.closeFlushTimeout,
		closeOnce:         sync.Once{},
	}

	return client, nil
}
