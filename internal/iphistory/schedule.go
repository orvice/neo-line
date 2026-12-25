package iphistory

import "time"

const (
	// DefaultMinSampleInterval is the shortest time between two DDNS samples.
	// A TTL below it (including zero) is clamped up to it so the sampler never
	// queries faster than once per minute.
	DefaultMinSampleInterval = 60 * time.Second
	// DefaultMaxSampleInterval is the longest time between two DDNS samples.
	// A TTL above it is clamped down to it, and a failing tracker never backs
	// off further than it.
	DefaultMaxSampleInterval = 300 * time.Second
)

// Schedule clamps the sampling cadence to a fixed window. It is pure and
// deterministic so the TTL and backoff boundaries can be verified exactly.
type Schedule struct {
	// MinInterval is the lower bound of the sample interval.
	MinInterval time.Duration
	// MaxInterval is the upper bound of the sample interval.
	MaxInterval time.Duration
}

// normalized fills in defaults and keeps the window ordered.
func (s Schedule) normalized() Schedule {
	if s.MinInterval <= 0 {
		s.MinInterval = DefaultMinSampleInterval
	}
	if s.MaxInterval <= 0 {
		s.MaxInterval = DefaultMaxSampleInterval
	}
	if s.MaxInterval < s.MinInterval {
		s.MaxInterval = s.MinInterval
	}
	return s
}

// clamp bounds one duration to the schedule window.
func (s Schedule) clamp(d time.Duration) time.Duration {
	n := s.normalized()
	if d < n.MinInterval {
		return n.MinInterval
	}
	if d > n.MaxInterval {
		return n.MaxInterval
	}
	return d
}

// SuccessInterval returns the delay before the next sample after a successful
// observation.
//
// The observed DNS TTL drives the cadence and is always clamped into the
// window, so a TTL of zero or a few seconds samples every MinInterval and a TTL
// above MaxInterval samples every MaxInterval. A tracker that configures a base
// period additionally tightens that cadence: it acts as an upper bound inside
// the same window, so an admin can ask for more frequent sampling than a long
// TTL would produce, but never for a cadence outside 60..300 seconds.
func (s Schedule) SuccessInterval(observedTTLSeconds uint32, baseInterval time.Duration) time.Duration {
	interval := s.clamp(time.Duration(observedTTLSeconds) * time.Second)
	if baseInterval > 0 {
		if base := s.clamp(baseInterval); base < interval {
			interval = base
		}
	}
	return interval
}

// NextSuccess returns the absolute next sample time after a success.
func (s Schedule) NextSuccess(now time.Time, observedTTLSeconds uint32, baseInterval time.Duration) time.Time {
	return now.Add(s.SuccessInterval(observedTTLSeconds, baseInterval))
}

// FailureInterval returns the retry delay after consecutiveFailures failures.
// It starts at MinInterval and doubles per failure, never exceeding
// MaxInterval, so a broken DDNS host is retried at most every MaxInterval.
func (s Schedule) FailureInterval(consecutiveFailures uint32) time.Duration {
	n := s.normalized()
	failures := consecutiveFailures
	if failures == 0 {
		failures = 1
	}
	interval := n.MinInterval
	for i := uint32(1); i < failures; i++ {
		if interval >= n.MaxInterval {
			return n.MaxInterval
		}
		interval *= 2
	}
	return s.clamp(interval)
}

// NextFailure returns the absolute retry time after a failed observation.
func (s Schedule) NextFailure(now time.Time, consecutiveFailures uint32) time.Time {
	return now.Add(s.FailureInterval(consecutiveFailures))
}
