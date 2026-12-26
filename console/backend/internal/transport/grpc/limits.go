package grpc

import (
	"context"
	"errors"
	"time"
)

// Bounds on what one tunnel may accumulate or execute at once. A tunnel peer is
// authenticated but still remote: without these caps it can pin unbounded
// memory, goroutines and streams on the other side with ordinary frames.
const (
	// tunnelMaxPendingRequests caps requests whose body is still arriving.
	tunnelMaxPendingRequests = 64
	// tunnelMaxConcurrentCalls caps executing forward/reverse calls.
	tunnelMaxConcurrentCalls = 16
	// tunnelMaxStreams caps live TCP-proxy streams.
	tunnelMaxStreams = 32
	// tunnelMaxRequestBodyBytes leaves room for FileCopy's 16 MiB payload plus
	// its small request header.
	tunnelMaxRequestBodyBytes = 16<<20 + 64<<10
	// tunnelMaxPendingBytes caps the aggregate buffered body bytes per tunnel.
	tunnelMaxPendingBytes = 64 << 20
	// tunnelMaxMessageBytes is the gRPC receive ceiling, above the body cap so
	// an over-limit frame still reaches the frame handler and gets a per-request
	// CallError instead of tearing down the tunnel. It stays within the
	// per-tunnel byte budget plus envelope headroom.
	tunnelMaxMessageBytes = tunnelMaxPendingBytes + 64<<10
	// tunnelMaxCallDuration caps one forward call independently of the caller's
	// clock. Caller-supplied deadlines in request headers are ignored, so a
	// skewed peer clock cannot cut a healthy call short; callers still enforce
	// their own shorter timeouts locally.
	tunnelMaxCallDuration = 180 * time.Second
)

// tunnelLimits is the set of per-tunnel bounds. Zero fields take the defaults
// above, so a zero-value limit set stays secure and tests can override just the
// field they exercise.
type tunnelLimits struct {
	maxPendingRequests  int
	maxConcurrentCalls  int
	maxStreams          int
	maxRequestBodyBytes int64
	maxPendingBytes     int64
}

func defaultTunnelLimits() tunnelLimits {
	return tunnelLimits{
		maxPendingRequests:  tunnelMaxPendingRequests,
		maxConcurrentCalls:  tunnelMaxConcurrentCalls,
		maxStreams:          tunnelMaxStreams,
		maxRequestBodyBytes: tunnelMaxRequestBodyBytes,
		maxPendingBytes:     tunnelMaxPendingBytes,
	}
}

func (l tunnelLimits) withDefaults() tunnelLimits {
	d := defaultTunnelLimits()
	if l.maxPendingRequests <= 0 {
		l.maxPendingRequests = d.maxPendingRequests
	}
	if l.maxConcurrentCalls <= 0 {
		l.maxConcurrentCalls = d.maxConcurrentCalls
	}
	if l.maxStreams <= 0 {
		l.maxStreams = d.maxStreams
	}
	if l.maxRequestBodyBytes <= 0 {
		l.maxRequestBodyBytes = d.maxRequestBodyBytes
	}
	if l.maxPendingBytes <= 0 {
		l.maxPendingBytes = d.maxPendingBytes
	}
	return l
}

// Limit refusals. They are per-request errors: the tunnel itself stays up.
var (
	errDuplicateRequestID     = errors.New("duplicate request id")
	errTooManyPendingRequests = errors.New("too many pending requests")
	errTooManyConcurrentCalls = errors.New("too many concurrent calls")
	errTooManyStreams         = errors.New("too many concurrent streams")
	errRequestBodyTooLarge    = errors.New("request body exceeds the tunnel size limit")
	errPendingBytesExceeded   = errors.New("tunnel pending data exceeds the size limit")
)

// callContext bounds one forward call to the longest tunnel budget instead of
// an unbounded context. It deliberately ignores RequestHeader.deadline_unix_ms:
// that value is an absolute timestamp from the caller's clock, and a peer whose
// clock runs fast would make every call expire immediately. Callers enforce
// their own shorter deadlines locally.
func callContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithDeadline(parent, time.Now().Add(tunnelMaxCallDuration))
}
