package consumer_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"

	"go-services/library/assert"
	"go-services/library/kafka/internal/consumer"
	"go-services/library/require"
)

// fakeClock is a manually advanced clock for grace-period tests.
type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.now = c.now.Add(d)
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func TestPollErrorPolicy_RetriableErrors(t *testing.T) {
	tests := map[string]error{
		"nil":                       nil,
		"network":                   errors.New("dial tcp: connection refused"),
		"not leader":                kerr.NotLeaderForPartition,
		"leader not available":      kerr.LeaderNotAvailable,
		"unknown server error code": &kerr.Error{Message: "CUSTOM", Code: 9000, Retriable: true, Description: ""},
	}

	for name, err := range tests {
		t.Run(name, func(t *testing.T) {
			policy := consumer.NewPollErrorPolicy(newFakeClock().Now, time.Minute)
			assert.Equal(t, policy.Classify(err), consumer.PollErrorRetry, "should stay retriable")
		})
	}
}

func TestPollErrorPolicy_ConfigurationErrorsAreFatal(t *testing.T) {
	tests := map[string]error{
		"sasl auth":            kerr.SaslAuthenticationFailed,
		"group auth":           kerr.GroupAuthorizationFailed,
		"topic auth":           kerr.TopicAuthorizationFailed,
		"cluster auth":         kerr.ClusterAuthorizationFailed,
		"invalid group id":     kerr.InvalidGroupID,
		"group id not found":   kerr.GroupIDNotFound,
		"invalid topic":        kerr.InvalidTopicException,
		"unsupported sasl":     kerr.UnsupportedSaslMechanism,
		"illegal sasl state":   kerr.IllegalSaslState,
		"wrapped group auth":   fmt.Errorf("poll failed: %w", kerr.GroupAuthorizationFailed),
		"joined with fatal":    errors.Join(errors.New("noise"), kerr.TopicAuthorizationFailed),
		"joined fatal in tail": errors.Join(errors.New("noise"), fmt.Errorf("nested: %w", kerr.ClusterAuthorizationFailed)),
	}

	for name, err := range tests {
		t.Run(name, func(t *testing.T) {
			policy := consumer.NewPollErrorPolicy(newFakeClock().Now, time.Minute)
			assert.Equal(t, policy.Classify(err), consumer.PollErrorFatal, "should be fatal")
		})
	}
}

func TestPollErrorPolicy_UnknownTopicEscalatesAfterGrace(t *testing.T) {
	clock := newFakeClock()
	policy := consumer.NewPollErrorPolicy(clock.Now, 10*time.Second)

	// First sighting starts the window; still retriable.
	assert.Equal(t, policy.Classify(kerr.UnknownTopicOrPartition), consumer.PollErrorRetry, "first sighting retry")

	clock.Advance(9 * time.Second)
	assert.Equal(t, policy.Classify(kerr.UnknownTopicOrPartition), consumer.PollErrorRetry, "inside grace retry")

	clock.Advance(time.Second)
	assert.Equal(t, policy.Classify(kerr.UnknownTopicOrPartition), consumer.PollErrorFatal, "grace elapsed fatal")
}

func TestPollErrorPolicy_UnknownTopicGraceDisabled(t *testing.T) {
	clock := newFakeClock()
	policy := consumer.NewPollErrorPolicy(clock.Now, 0)

	for range 3 {
		assert.Equal(t, policy.Classify(kerr.UnknownTopicOrPartition), consumer.PollErrorRetry, "grace disabled stays retry")
		clock.Advance(time.Hour)
	}
}

func TestPollErrorPolicy_ResetRestartsGrace(t *testing.T) {
	clock := newFakeClock()
	policy := consumer.NewPollErrorPolicy(clock.Now, 10*time.Second)

	clock.Advance(10 * time.Second)
	assert.Equal(t, policy.Classify(kerr.UnknownTopicOrPartition), consumer.PollErrorRetry, "start window")

	clock.Advance(10 * time.Second)
	assert.Equal(t, policy.Classify(kerr.UnknownTopicOrPartition), consumer.PollErrorFatal, "window elapsed")

	// A successful poll means the topic appeared; a later error is a new
	// condition and must get a fresh window.
	policy.Reset()
	assert.Equal(t, policy.Classify(kerr.UnknownTopicOrPartition), consumer.PollErrorRetry, "fresh window after reset")
}

func TestPollErrorPolicy_FatalDoesNotNeedGrace(t *testing.T) {
	clock := newFakeClock()
	policy := consumer.NewPollErrorPolicy(clock.Now, time.Hour)

	assert.Equal(t, policy.Classify(kerr.SaslAuthenticationFailed), consumer.PollErrorFatal, "auth fatal immediately")
}

// TestPollErrorPolicy_WrappedUnknownTopic ensures errors.As-based extraction is
// used: kerr.Error does not implement Is, so pointer comparison alone would
// fail for wrapped unknown-topic errors.
func TestPollErrorPolicy_WrappedUnknownTopic(t *testing.T) {
	clock := newFakeClock()
	policy := consumer.NewPollErrorPolicy(clock.Now, time.Second)

	wrapped := fmt.Errorf("fetch for topic %q: %w", "users.created", kerr.UnknownTopicOrPartition)
	assert.Equal(t, policy.Classify(wrapped), consumer.PollErrorRetry, "first sighting starts window")

	clock.Advance(time.Second)
	assert.Equal(t, policy.Classify(wrapped), consumer.PollErrorFatal, "grace applies to wrapped error")
}

// TestPollErrorPolicy_NewWithNilClockDefaults pins the constructor contract: a
// nil clock falls back to time.Now instead of panicking on first use.
func TestPollErrorPolicy_NewWithNilClockDefaults(t *testing.T) {
	policy := consumer.NewPollErrorPolicy(nil, time.Minute)
	require.NotNil(t, policy, "policy should not be nil")

	assert.Equal(t, policy.Classify(kerr.UnknownTopicOrPartition), consumer.PollErrorRetry, "first sighting starts a window")
	policy.Reset()
	assert.Equal(t, policy.Classify(kerr.SaslAuthenticationFailed), consumer.PollErrorFatal, "classification works")
}
