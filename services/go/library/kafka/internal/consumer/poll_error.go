package consumer

import (
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
)

// PollErrorVerdict is the outcome of classifying a Kafka poll error.
type PollErrorVerdict int

const (
	// PollErrorRetry means the poll loop should log the error and keep polling.
	// The condition may clear on its own (transient broker or leadership error).
	PollErrorRetry PollErrorVerdict = iota

	// PollErrorFatal means retrying cannot succeed without an operator change
	// (credentials, ACLs, group id) and the run must fail loudly.
	PollErrorFatal
)

// fatalPollErrorCodes are Kafka error codes that no amount of retrying can
// resolve: the consumer is authenticated incorrectly, is not authorized, or is
// configured with a group id the broker rejects. Leaving these as warnings is
// what makes a misconfigured consumer look healthy while consuming nothing.
var fatalPollErrorCodes = map[int16]struct{}{
	kerr.SaslAuthenticationFailed.Code:   {},
	kerr.UnsupportedSaslMechanism.Code:   {},
	kerr.IllegalSaslState.Code:           {},
	kerr.GroupAuthorizationFailed.Code:   {},
	kerr.TopicAuthorizationFailed.Code:   {},
	kerr.ClusterAuthorizationFailed.Code: {},
	kerr.InvalidGroupID.Code:             {},
	kerr.GroupIDNotFound.Code:            {},
	kerr.InvalidTopicException.Code:      {},
}

// PollErrorPolicy classifies poll errors for the consumer loop.
//
// It is stateful (it tracks the unknown-topic window) and is driven from the
// single poll-loop goroutine; it is not safe for concurrent use.
type PollErrorPolicy struct {
	now               func() time.Time
	unknownTopicSince time.Time
	unknownTopicGrace time.Duration
}

// NewPollErrorPolicy creates a policy with an injectable clock. A nil clock
// falls back to time.Now; unknownTopicGrace is how long UNKNOWN_TOPIC_OR_PARTITION
// may persist before the run fails.
func NewPollErrorPolicy(now func() time.Time, unknownTopicGrace time.Duration) *PollErrorPolicy {
	if now == nil {
		now = time.Now
	}
	return &PollErrorPolicy{
		now:               now,
		unknownTopicSince: time.Time{},
		unknownTopicGrace: unknownTopicGrace,
	}
}

// Classify returns the verdict for one poll error. It records the first sighting
// of an unknown-topic error and reports fatal once the grace has elapsed. Every
// Kafka error reachable through wrapping and errors.Join is inspected, so a
// fatal code cannot be masked by a retriable one higher in the tree.
func (p *PollErrorPolicy) Classify(err error) PollErrorVerdict {
	codes := kafkaErrorCodes(err)
	unknownTopic := false
	for _, code := range codes {
		if _, fatal := fatalPollErrorCodes[code]; fatal {
			return PollErrorFatal
		}
		if code == kerr.UnknownTopicOrPartition.Code {
			unknownTopic = true
		}
	}
	if !unknownTopic {
		return PollErrorRetry
	}
	return p.classifyUnknownTopic()
}

// IsUnknownTopicError reports whether err carries UNKNOWN_TOPIC_OR_PARTITION at
// any depth. The poll loop uses it to decide whether an unknown-topic grace
// window is still relevant.
func IsUnknownTopicError(err error) bool {
	for _, code := range kafkaErrorCodes(err) {
		if code == kerr.UnknownTopicOrPartition.Code {
			return true
		}
	}
	return false
}

// IsFatalKafkaError reports whether err carries a configuration error at any
// depth: bad SASL credentials, missing ACLs, or a rejected group id. It is the
// code-level predicate shared by Classify and the broker-connect hook, which
// sees authentication failures that never surface as fetch errors.
func IsFatalKafkaError(err error) bool {
	for _, code := range kafkaErrorCodes(err) {
		if _, fatal := fatalPollErrorCodes[code]; fatal {
			return true
		}
	}
	return false
}

// Reset clears the unknown-topic grace window. Call it after a poll that did not
// report an unknown-topic error: the topic exists (or a different condition is
// in play), so a later unknown-topic error is a new condition and gets a full
// grace period.
func (p *PollErrorPolicy) Reset() {
	p.unknownTopicSince = time.Time{}
}

func (p *PollErrorPolicy) classifyUnknownTopic() PollErrorVerdict {
	if p.unknownTopicGrace <= 0 {
		return PollErrorRetry
	}
	if p.unknownTopicSince.IsZero() {
		p.unknownTopicSince = p.now()
		return PollErrorRetry
	}
	if p.now().Sub(p.unknownTopicSince) >= p.unknownTopicGrace {
		return PollErrorFatal
	}
	return PollErrorRetry
}

// kafkaErrorCodes collects every Kafka error code reachable from err through
// wrapping and errors.Join. kerr.Error does not implement Is, so pointer
// comparison would miss wrapped code, and errors.As stops at the first match,
// which would hide a fatal code joined after a retriable one.
func kafkaErrorCodes(err error) []int16 {
	codes := make([]int16, 0, 1)
	var walk func(error)
	walk = func(current error) {
		if current == nil {
			return
		}
		if kerrErr, ok := current.(*kerr.Error); ok {
			codes = append(codes, kerrErr.Code)
			return
		}
		switch unwrapped := current.(type) {
		case interface{ Unwrap() []error }:
			for _, child := range unwrapped.Unwrap() {
				walk(child)
			}
		case interface{ Unwrap() error }:
			walk(unwrapped.Unwrap())
		}
	}
	walk(err)
	return codes
}
