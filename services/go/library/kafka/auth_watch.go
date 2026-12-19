package kafka

import (
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"go-services/library/kafka/internal/consumer"
)

// authFailure is a one-shot signal for a non-retriable broker authentication
// error. Authentication runs on the connection path, not in the poll loop, so
// kgo retries the connection forever and never reports it as a fetch error. The
// hook records the first failure here and Consumer.Run turns it into a run
// failure so a bad password cannot hide behind an apparently idle consumer.
//
// The latch is per-Client and terminal: once a fatal connect error is observed,
// every later Run on that Consumer fails with it. Credentials and ACLs are
// startup configuration, so the remedy is a new Client (typically a process
// restart), not an in-process retry.
type authFailure struct {
	err  error
	done chan struct{}
	once sync.Once
}

// newAuthFailure creates an unsignalled auth-failure latch.
func newAuthFailure() *authFailure {
	return &authFailure{
		err:  nil,
		done: make(chan struct{}),
		once: sync.Once{},
	}
}

// fail records the first authentication error. Later errors are ignored: the
// first one is the cause the operator needs.
func (a *authFailure) fail(err error) {
	a.once.Do(func() {
		a.err = err
		close(a.done)
	})
}

// Done returns a channel closed when the first authentication failure lands.
func (a *authFailure) Done() <-chan struct{} {
	return a.done
}

// Err returns the recorded authentication error, or nil. Safe to call after
// Done is closed (sync.Once provides the happens-before edge).
func (a *authFailure) Err() error {
	return a.err
}

// saslConnectHook escalates non-retriable broker connection failures. kgo calls
// it with the result of dial + TLS + the SASL handshake, which is the only place
// a credential failure is visible.
type saslConnectHook struct {
	failure *authFailure
}

// OnBrokerConnect records configuration-level connection failures (bad SASL
// credentials, unsupported mechanism, illegal SASL state).
func (h saslConnectHook) OnBrokerConnect(
	_ kgo.BrokerMetadata,
	_ time.Duration,
	_ net.Conn,
	err error,
) {
	if err == nil {
		return
	}
	if consumer.IsFatalKafkaError(err) {
		h.failure.fail(fmt.Errorf("kafka broker authentication failed: %w", err))
	}
}
