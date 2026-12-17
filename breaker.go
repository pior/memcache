package memcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pior/memcache/meta"
	"github.com/sony/gobreaker/v2"
)

// BreakerConfig configures the circuit breaker guarding each server.
//
// Every server gets its own breaker. While the breaker is closed, operations
// flow normally and their outcomes are counted. When failures dominate (see
// TripMinRequests and TripFailureRatio), the breaker opens: operations to
// that server fail immediately with ErrBreakerOpen instead of tying up
// connections on a server that is misbehaving. After OpenDuration the breaker
// becomes half-open and lets HalfOpenMaxRequests probe operations through: if
// a probe fails the breaker reopens, once they all succeed it closes.
//
// Only transport-level errors count as failures: dial errors, socket I/O
// errors, and operations cut off by the operation timeout
// ([Config.OperationTimeout]).
// A cache miss is a normal outcome, not a failure. Errors caused by the
// caller — a canceled context, an expired caller deadline, a request rejected
// by client-side validation — say nothing about server health and are not
// counted at all, in either direction.
//
// # Callers need a budget looser than OperationTimeout
//
// Because a caller's own deadline is excluded, a timeout counts against the
// server only when [Config.OperationTimeout] is the binding deadline. If every
// caller passes a context deadline at or below OperationTimeout, a hung
// server's timeouts are attributed to the caller and excluded: the breaker
// never opens, never sheds, and every operation keeps paying the full timeout.
// The breaker looks configured but is inert for exactly the failure it exists
// to contain.
//
// So size the two together. Set OperationTimeout to what a healthy server
// should never exceed, and let callers pass a looser budget (or no deadline at
// all, which is capped at OperationTimeout anyway).
//
// # Choosing the policy
//
// The zero value — Enabled alone — is the usual choice; the defaults below
// come from the stress and chaos runs. When tuning, the trade-off is reaction
// speed against sensitivity to noise: a shorter TripWindow and a lower
// TripMinRequests react faster but trip on a blip, a higher TripFailureRatio
// tolerates partial failure, and OpenDuration is what a false trip costs (that
// much fast-failing traffic before the next probe).
type BreakerConfig struct {
	// Enabled turns the circuit breaker on. When false (the zero value) no
	// breaker is created, every operation is always attempted, and the other
	// fields are ignored.
	Enabled bool

	// TripMinRequests is the minimum number of operations that must have been
	// observed within TripWindow before the breaker can trip. Below this
	// volume the failure ratio is statistically meaningless (one failure out
	// of two operations is not an outage), so the breaker stays closed
	// regardless of the ratio.
	// The default is DefaultBreakerTripMinRequests (10).
	TripMinRequests int

	// TripFailureRatio is the fraction of failed operations at which the
	// breaker trips. Each time an operation fails, the breaker looks at the
	// operations observed within TripWindow and opens when at least
	// TripMinRequests were observed and failures/operations reaches this
	// ratio. Must be in (0, 1]: 0.6 means "open when 60% of recent
	// operations failed", 1 means "open only when every recent operation
	// failed".
	// The default is DefaultBreakerTripFailureRatio (0.6).
	TripFailureRatio float64

	// TripWindow is how far back the trip condition looks: the operation and
	// failure counts cover approximately the last TripWindow (a rolling
	// window), so old failures age out and cannot combine with fresh ones to
	// trip the breaker long after a blip.
	// The default is DefaultBreakerTripWindow (10s).
	TripWindow time.Duration

	// OpenDuration is how long the breaker stays open after tripping. While
	// open, every operation to the server fails immediately with
	// ErrBreakerOpen, without dialing or using a connection. When it
	// elapses, the breaker becomes half-open and probes the server.
	// The default is DefaultBreakerOpenDuration (5s).
	OpenDuration time.Duration

	// HalfOpenMaxRequests is the number of operations let through while the
	// breaker is half-open; any further operations fail with ErrBreakerOpen
	// until the probes complete. A single failed probe reopens the breaker
	// for another OpenDuration; once this many probes have succeeded the
	// breaker closes.
	// The default is DefaultBreakerHalfOpenMaxRequests (1).
	HalfOpenMaxRequests int

	// OnStateChange, if set, is called whenever a server's breaker changes
	// state. address is the server's host:port; from and to are the states it
	// moved between (never BreakerDisabled).
	// It is called synchronously from the operation's goroutine while the
	// breaker's internal lock is held: it must return quickly and must not
	// perform memcache operations. Use it for logging and metrics.
	OnStateChange func(address string, from, to BreakerState)
}

// Defaults for BreakerConfig. A field left at zero (or negative) gets its
// default.
const (
	// DefaultBreakerTripMinRequests requires a meaningful sample before the
	// failure ratio is trusted; it also means very-low-traffic pools (under
	// one operation per second) never trip, which is fine: a breaker
	// protects against load piling onto a bad server, and there is no
	// pile-up without load.
	DefaultBreakerTripMinRequests = 10

	// DefaultBreakerTripFailureRatio tolerates transient error bursts (a
	// rolling restart, a dropped connection) but trips well before total
	// failure.
	DefaultBreakerTripFailureRatio = 0.6

	// DefaultBreakerTripWindow keeps the counts fresh: with the default
	// operation timeout of 1s, a short window bounds how much healthy
	// history a sudden outage has to overcome before the ratio trips.
	DefaultBreakerTripWindow = 10 * time.Second

	// DefaultBreakerOpenDuration sheds load long enough for a struggling
	// server to recover while retesting quickly: a false trip costs at most
	// a few seconds of fast-failing operations.
	DefaultBreakerOpenDuration = 5 * time.Second

	// DefaultBreakerHalfOpenMaxRequests closes the breaker after a single
	// successful probe: memcache operations are cheap and frequent, so one
	// probe per OpenDuration is signal enough, and a failed probe reopens
	// immediately anyway.
	DefaultBreakerHalfOpenMaxRequests = 1
)

// newBreaker builds the breaker for one server, or returns nil when the
// breaker is disabled. The underlying gobreaker package is an implementation
// detail: its types and errors never cross the public API (see BreakerConfig,
// BreakerMetrics and ErrBreakerOpen).
func newBreaker(addr string, config BreakerConfig) *gobreaker.CircuitBreaker[bool] {
	if !config.Enabled {
		return nil
	}

	if config.TripMinRequests <= 0 {
		config.TripMinRequests = DefaultBreakerTripMinRequests
	}
	if config.TripFailureRatio <= 0 {
		config.TripFailureRatio = DefaultBreakerTripFailureRatio
	}
	if config.TripWindow <= 0 {
		config.TripWindow = DefaultBreakerTripWindow
	}
	if config.OpenDuration <= 0 {
		config.OpenDuration = DefaultBreakerOpenDuration
	}
	if config.HalfOpenMaxRequests <= 0 {
		config.HalfOpenMaxRequests = DefaultBreakerHalfOpenMaxRequests
	}

	settings := gobreaker.Settings{
		Name:        addr,
		MaxRequests: uint32(config.HalfOpenMaxRequests),
		Interval:    config.TripWindow,
		// Sub-window buckets make the counts a rolling window over
		// TripWindow instead of a fixed window that periodically resets
		// to zero.
		BucketPeriod: config.TripWindow / 10,
		Timeout:      config.OpenDuration,
		ReadyToTrip: func(counts gobreaker.Counts) bool {
			// Requests includes excluded operations (caller cancellations,
			// invalid requests). They say nothing about server health, so
			// the trip condition must not let them dilute the ratio.
			if counts.Requests < counts.TotalExclusions {
				return false
			}
			counted := int(counts.Requests - counts.TotalExclusions)
			return counted >= config.TripMinRequests &&
				float64(counts.TotalFailures) >= config.TripFailureRatio*float64(counted)
		},
		IsExcluded: isBreakerExcluded,
	}
	if config.OnStateChange != nil {
		onStateChange := config.OnStateChange
		settings.OnStateChange = func(name string, from, to gobreaker.State) {
			onStateChange(name, breakerState(from), breakerState(to))
		}
	}

	return gobreaker.NewCircuitBreaker[bool](settings)
}

// mapBreakerRejection converts gobreaker's rejection errors (open state,
// half-open probe quota exhausted) into the exported ErrBreakerOpen sentinel,
// so callers can detect rejections without importing gobreaker. Any other
// error passes through unchanged.
func mapBreakerRejection(err error) error {
	if errors.Is(err, gobreaker.ErrOpenState) || errors.Is(err, gobreaker.ErrTooManyRequests) {
		return ErrBreakerOpen
	}
	return err
}

// isBreakerExcluded reports errors that say nothing about server health: a
// caller cancellation or deadline, and requests rejected by client-side
// validation. A socket timeout counts as a server failure only when the
// operator-configured OperationTimeout was the binding deadline; when a caller-imposed
// deadline caused it, Connection also wraps the caller's context error and the
// timeout is excluded here. A dial cut short by DialTimeout counts too: the
// constructor turns it into os.ErrDeadlineExceeded (see dialError).
func isBreakerExcluded(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	_, isInvalidRequest := errors.AsType[*meta.InvalidRequestError](err)
	return isInvalidRequest
}

// BreakerState is the state of one server's circuit breaker.
type BreakerState int

const (
	// BreakerDisabled means no breaker is configured for the server: every
	// operation is always attempted. It is the zero value.
	BreakerDisabled BreakerState = iota
	BreakerClosed                // operations flow normally and are counted
	BreakerHalfOpen              // probing the server with a limited number of operations
	BreakerOpen                  // shedding: operations fail fast with ErrBreakerOpen
)

func (s BreakerState) String() string {
	switch s {
	case BreakerClosed:
		return "closed"
	case BreakerHalfOpen:
		return "half-open"
	case BreakerOpen:
		return "open"
	case BreakerDisabled:
		return "disabled"
	default:
		return fmt.Sprintf("BreakerState(%d)", int(s))
	}
}

// breakerState maps gobreaker's state onto the exported enum, keeping the
// dependency's type out of the public API.
func breakerState(s gobreaker.State) BreakerState {
	switch s {
	case gobreaker.StateClosed:
		return BreakerClosed
	case gobreaker.StateHalfOpen:
		return BreakerHalfOpen
	case gobreaker.StateOpen:
		return BreakerOpen
	default:
		return BreakerDisabled
	}
}

// BreakerMetrics is a snapshot of a server's circuit breaker. When no breaker
// is configured, State is BreakerDisabled and the counts are zero.
//
// Unlike the lifetime counters in ConnPoolMetrics, these counts are not
// monotonic: they cover only the operations observed within the current
// TripWindow and drop back as that window rolls forward. Export them as
// gauges, never as Prometheus counters.
type BreakerMetrics struct {
	State                BreakerState
	Requests             int
	TotalSuccesses       int
	TotalFailures        int
	ConsecutiveSuccesses int
	ConsecutiveFailures  int
}
