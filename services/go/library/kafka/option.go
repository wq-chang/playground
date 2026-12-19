package kafka

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// AuthConfig contains credentials and mechanism for SASL authentication.
type AuthConfig struct {
	// Username is the SASL username.
	Username string
	// Password is the SASL password.
	Password string
	// Mechanism selects the SASL mechanism, such as PLAIN or SCRAM-SHA-256.
	Mechanism AuthMechanism
}

// registration is a subscription queued by a construction option. Ack mode is
// resolved at finalize time for WithTopic/WithBatchTopic so that the position
// of WithAckMode on the option list cannot silently change the result.
type registration struct {
	subscription    Subscription
	ackModeExplicit bool
}

// config holds the configuration for a Kafka consumer.
type config struct {
	// auth is the SASL authentication configuration.
	auth *AuthConfig
	// logger is the logger used by the consumer.
	logger *slog.Logger
	// groupId is the Kafka consumer group ID.
	groupId string
	// brokers is the list of seed brokers.
	brokers []string
	// registrations holds construction-time topic registrations in option order.
	registrations []registration
	// subscriptions stores the materialized topic registrations. It is built by
	// finalize once every option has been applied.
	subscriptions map[string]Subscription
	// kgoOpts are additional franz-go client options.
	kgoOpts []kgo.Opt
	// workers is the max number of handler invocations processed concurrently
	// across all per-partition runners.
	workers int
	// defaultAckMode determines which acknowledgment mode is applied by the
	// compatibility topic APIs.
	defaultAckMode AckMode
	// fetchMaxRecords is the max number of records returned by a single PollRecords call.
	// Defaults to 500, matching Apache Kafka's max.poll.records default.
	fetchMaxRecords int
	// queueCapacity is the per-partition record queue capacity. Defaults to 64.
	queueCapacity int
	// flushInterval is the periodic commit loop interval. Defaults to 500ms.
	flushInterval time.Duration
	// debounceInterval is the debounce window for request-flush coalescing. Defaults to 100ms.
	debounceInterval time.Duration
	// shutdownTimeout is the maximum time for drain + final commit during
	// graceful shutdown. Defaults to 30 seconds.
	shutdownTimeout time.Duration
	// unknownTopicGrace is how long a poll may keep failing with
	// UNKNOWN_TOPIC_OR_PARTITION before the run fails. A non-positive value
	// keeps the error retriable forever. Defaults to 60 seconds.
	unknownTopicGrace time.Duration
	// dispatchTimeout bounds how long one dispatch pass may block waiting for
	// partition queue capacity before control returns to the poll loop, which
	// must call AllowRebalance to keep the consumer group healthy. Defaults to
	// 5 seconds.
	dispatchTimeout time.Duration
	// closeFlushTimeout bounds the producer flush performed by Client.Close so
	// buffered asynchronous records are not dropped on shutdown. Defaults to
	// 5 seconds.
	closeFlushTimeout time.Duration
}

// newConfig creates a new kafka config with default values.
func newConfig(brokers []string, groupId string) *config {
	return &config{
		auth:              nil,
		logger:            slog.Default(),
		groupId:           groupId,
		brokers:           brokers,
		registrations:     []registration{},
		subscriptions:     make(map[string]Subscription),
		kgoOpts:           []kgo.Opt{},
		workers:           16,
		defaultAckMode:    AckModeAtLeastOnce,
		fetchMaxRecords:   500,
		queueCapacity:     64,
		flushInterval:     500 * time.Millisecond,
		debounceInterval:  100 * time.Millisecond,
		shutdownTimeout:   30 * time.Second,
		unknownTopicGrace: 60 * time.Second,
		dispatchTimeout:   5 * time.Second,
		closeFlushTimeout: 5 * time.Second,
	}
}

// finalize validates the assembled configuration and materializes the queued
// topic registrations. It must run after every option has been applied.
func (c *config) finalize() error {
	if len(c.brokers) == 0 {
		return fmt.Errorf("at least one broker is required")
	}
	if c.groupId == "" {
		return fmt.Errorf("consumer group id must not be empty")
	}
	if c.logger == nil {
		c.logger = slog.Default()
	}

	subscriptions := make(map[string]Subscription, len(c.registrations))
	for _, reg := range c.registrations {
		sub := reg.subscription
		if !reg.ackModeExplicit {
			sub.AckMode = c.defaultAckMode
		}
		normalized, err := sub.Normalize()
		if err != nil {
			return fmt.Errorf("subscription %q: %w", sub.Topic, err)
		}
		if _, ok := subscriptions[normalized.Topic]; ok {
			return fmt.Errorf("topic handler already registered for %q", normalized.Topic)
		}
		subscriptions[normalized.Topic] = normalized
	}
	c.subscriptions = subscriptions
	return nil
}

// Option configures the shared Client created by New.
//
// An option returns an error for invalid input instead of panicking, so
// configuration mistakes surface as a New error the caller can act on. Options
// that tune a duration or a count ignore non-positive values and keep their
// default rather than failing.
type Option func(*config) error

// WithAuth configures SASL authentication for the shared client.
func WithAuth(username, password string, mechanism AuthMechanism) Option {
	return func(c *config) error {
		c.auth = &AuthConfig{
			Username:  username,
			Password:  password,
			Mechanism: mechanism,
		}
		return nil
	}
}

// WithTLS enables TLS for broker connections using the given configuration.
// Pass a config built from the system roots (for example
// &tls.Config{MinVersion: tls.VersionTLS12}) or one carrying a private CA.
// Combine with WithAuth for SASL_SSL listeners.
func WithTLS(tlsConfig *tls.Config) Option {
	return func(c *config) error {
		if tlsConfig == nil {
			return fmt.Errorf("tls config must not be nil")
		}
		c.kgoOpts = append(c.kgoOpts, kgo.DialTLSConfig(tlsConfig))
		return nil
	}
}

// WithLogger sets the logger used by the consumer runtime.
func WithLogger(logger *slog.Logger) Option {
	return func(c *config) error {
		c.logger = logger
		return nil
	}
}

// WithKgoOptions appends raw franz-go options to the shared client
// configuration.
func WithKgoOptions(opts ...kgo.Opt) Option {
	return func(c *config) error {
		c.kgoOpts = append(c.kgoOpts, opts...)
		return nil
	}
}

// WithConsumeResetOffset sets where consumption starts when a partition has no
// committed offset for this consumer group, and where an out-of-range offset
// resets to. franz-go's default is AtStart (Kafka's "earliest"), which replays
// the whole topic for a brand-new or changed group id. Set this explicitly when
// a deployment must not replay history, for example
// kafka.WithConsumeResetOffset(kgo.NewOffset().AtEnd()).
func WithConsumeResetOffset(offset kgo.Offset) Option {
	return func(c *config) error {
		c.kgoOpts = append(c.kgoOpts, kgo.ConsumeResetOffset(offset))
		return nil
	}
}

// --- Consumer Specific Options ---

// WithWorkers sets the maximum number of handler invocations processed
// concurrently across all per-partition runners.
func WithWorkers(workers int) Option {
	return func(c *config) error {
		if workers > 0 {
			c.workers = workers
		}
		return nil
	}
}

// WithAckMode sets the default acknowledgment mode used by WithTopic,
// WithBatchTopic, Consumer.AddTopic, and Consumer.AddBatchTopic. It may appear
// anywhere on the option list: construction-time topic registrations resolve
// their ack mode after all options have been applied.
func WithAckMode(mode AckMode) Option {
	return func(c *config) error {
		c.defaultAckMode = mode
		return nil
	}
}

// WithSubscription registers a processing subscription during client
// construction.
//
// For runtime registration after New, use Consumer.AddSubscription.
func WithSubscription(subscription Subscription) Option {
	return func(c *config) error {
		c.registrations = append(c.registrations, registration{
			subscription:    subscription,
			ackModeExplicit: true,
		})
		return nil
	}
}

// WithTopic registers a single-record processing handler for a specific Kafka
// topic during client construction.
//
// The created subscription uses the default acknowledgment mode configured by
// WithAckMode, regardless of where WithAckMode appears on the option list. For
// runtime registration after New, use Consumer.AddTopic.
func WithTopic(topic string, handler Handler) Option {
	return func(c *config) error {
		c.registrations = append(c.registrations, registration{
			subscription:    newDefaultSubscription(topic, handler, AckModeAtLeastOnce),
			ackModeExplicit: false,
		})
		return nil
	}
}

// WithBatchTopic registers a batch processing handler for a specific Kafka
// topic during client construction.
//
// The created subscription uses the default acknowledgment mode configured by
// WithAckMode, regardless of where WithAckMode appears on the option list. For
// runtime registration after New, use Consumer.AddBatchTopic.
func WithBatchTopic(topic string, handler BatchHandler) Option {
	return func(c *config) error {
		c.registrations = append(c.registrations, registration{
			subscription:    newDefaultBatchSubscription(topic, handler, AckModeAtLeastOnce),
			ackModeExplicit: false,
		})
		return nil
	}
}

// WithFetchMaxRecords sets the maximum number of records returned by a single
// PollRecords call. Defaults to 500, matching Apache Kafka's max.poll.records.
// Pass -1 for unlimited (poll all available records).
func WithFetchMaxRecords(n int) Option {
	return func(c *config) error {
		if n > 0 || n == -1 {
			c.fetchMaxRecords = n
		}
		return nil
	}
}

// WithQueueCapacity sets the per-partition record queue capacity.
// Larger values increase memory usage but reduce backpressure pauses.
// Defaults to 64.
func WithQueueCapacity(n int) Option {
	return func(c *config) error {
		if n > 0 {
			c.queueCapacity = n
		}
		return nil
	}
}

// WithFlushInterval sets the periodic commit loop interval. Defaults to 500ms.
func WithFlushInterval(d time.Duration) Option {
	return func(c *config) error {
		if d > 0 {
			c.flushInterval = d
		}
		return nil
	}
}

// WithDebounceInterval sets the debounce window for request-flush
// coalescing. Defaults to 100ms.
func WithDebounceInterval(d time.Duration) Option {
	return func(c *config) error {
		if d > 0 {
			c.debounceInterval = d
		}
		return nil
	}
}

// WithShutdownTimeout sets the maximum time for drain + final commit during
// graceful shutdown. Defaults to 30 seconds.
func WithShutdownTimeout(d time.Duration) Option {
	return func(c *config) error {
		if d > 0 {
			c.shutdownTimeout = d
		}
		return nil
	}
}

// WithUnknownTopicGracePeriod sets how long a poll may keep failing with
// UNKNOWN_TOPIC_OR_PARTITION before Consumer.Run fails. This tolerates the
// normal startup ordering where the consumer starts before the topic exists or
// before the first producer creates it, while still turning a permanently
// misspelled topic into a loud run failure instead of an endless warning loop.
// Defaults to 60 seconds. A non-positive duration disables escalation, leaving
// the error retriable forever.
func WithUnknownTopicGracePeriod(d time.Duration) Option {
	return func(c *config) error {
		c.unknownTopicGrace = d
		return nil
	}
}

// WithDispatchTimeout bounds how long one dispatch pass may block waiting for
// partition queue capacity. When the timeout elapses, the undelivered records
// are carried into the next dispatch pass and control returns to the poll loop
// so it can call AllowRebalance before the consumer group's rebalance timeout
// expires. Records are never dropped: they stay buffered until a worker drains
// capacity. Defaults to 5 seconds.
func WithDispatchTimeout(d time.Duration) Option {
	return func(c *config) error {
		if d > 0 {
			c.dispatchTimeout = d
		}
		return nil
	}
}

// WithCloseFlushTimeout bounds the producer flush that Client.Close performs
// before shutting the client down, so buffered asynchronous Produce records are
// not discarded on shutdown. Defaults to 5 seconds.
func WithCloseFlushTimeout(d time.Duration) Option {
	return func(c *config) error {
		if d > 0 {
			c.closeFlushTimeout = d
		}
		return nil
	}
}

// --- Producer Specific Options ---

// WithProducerAcks sets the broker acknowledgment requirement for produced
// records.
func WithProducerAcks(acks kgo.Acks) Option {
	return func(c *config) error {
		c.kgoOpts = append(c.kgoOpts, kgo.RequiredAcks(acks))
		return nil
	}
}
