//go:build !no_extra_providers

package cdnread

import "sync/atomic"

// Counters are cumulative since process start, summed over every cdnread
// storage in the process. They cover only pack blobs read from the CDN;
// blobs read through the S3-compatible write path are not counted.
//
// A consumer that wants rates polls ReadCounters periodically and works on
// differences between successive values.
type Counters struct {
	Reads        int64 // CDN GetBlob calls; Requests - Reads is the number of retry attempts
	Requests     int64 // CDN GETs sent; each retry attempt counts
	Throttled    int64 // 429 responses
	ServerErrors int64 // 500, 502, 503 and 504 responses
	Transport    int64 // transport errors and failed body copies, ctx cancellation excluded
}

//nolint:gochecknoglobals
var (
	cdnReads        atomic.Int64
	cdnRequests     atomic.Int64
	cdnThrottled    atomic.Int64
	cdnServerErrors atomic.Int64
	cdnTransport    atomic.Int64
)

// ReadCounters returns the current values. Safe for concurrent use.
func ReadCounters() Counters {
	return Counters{
		Reads:        cdnReads.Load(),
		Requests:     cdnRequests.Load(),
		Throttled:    cdnThrottled.Load(),
		ServerErrors: cdnServerErrors.Load(),
		Transport:    cdnTransport.Load(),
	}
}
