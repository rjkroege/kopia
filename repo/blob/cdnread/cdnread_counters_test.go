//go:build !no_extra_providers

package cdnread

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/gather"
	"github.com/kopia/kopia/internal/testlogging"
	"github.com/kopia/kopia/repo/blob"
)

// Counters are process-wide, so these tests take a snapshot before acting and
// check differences. None of the tests in this package call t.Parallel.

func countersSince(before Counters) Counters {
	after := ReadCounters()

	return Counters{
		Reads:        after.Reads - before.Reads,
		Requests:     after.Requests - before.Requests,
		Throttled:    after.Throttled - before.Throttled,
		ServerErrors: after.ServerErrors - before.ServerErrors,
		Transport:    after.Transport - before.Transport,
	}
}

// failOnceThen answers the first request with status and every later one with
// the test blob.
func failOnceThen(status int) http.HandlerFunc {
	var calls atomic.Int32

	return func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(status)
			return
		}

		_, _ = w.Write([]byte(testBlobContent))
	}
}

func getPackBlob(t *testing.T, ctx context.Context, s *splitPathStorage, id blob.ID) error {
	t.Helper()

	var output gather.WriteBuffer
	defer output.Close()

	err := s.GetBlob(ctx, id, 0, -1, &output)
	if err == nil {
		require.Equal(t, testBlobContent, string(output.ToByteSlice()))
	}

	return err
}

func TestCounters_ThrottledThenOK(t *testing.T) {
	s := newTestStorage(t, failOnceThen(http.StatusTooManyRequests))

	before := ReadCounters()

	require.NoError(t, getPackBlob(t, testlogging.Context(t), s, "psome-blob"))
	require.Equal(t, Counters{Reads: 1, Requests: 2, Throttled: 1}, countersSince(before))
}

func TestCounters_ServerErrorsThenOK(t *testing.T) {
	for _, status := range []int{
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			s := newTestStorage(t, failOnceThen(status))

			before := ReadCounters()

			require.NoError(t, getPackBlob(t, testlogging.Context(t), s, "psome-blob"))
			require.Equal(t, Counters{Reads: 1, Requests: 2, ServerErrors: 1}, countersSince(before))
		})
	}
}

func TestCounters_BodyCutShortThenOK(t *testing.T) {
	var calls atomic.Int32

	s := newTestStorage(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			// Promise more than is sent, then drop the connection.
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte(testBlobContent))
			http.NewResponseController(w).Flush() //nolint:errcheck

			panic(http.ErrAbortHandler)
		}

		_, _ = w.Write([]byte(testBlobContent))
	})

	before := ReadCounters()

	require.NoError(t, getPackBlob(t, testlogging.Context(t), s, "psome-blob"))
	require.Equal(t, Counters{Reads: 1, Requests: 2, Transport: 1}, countersSince(before))
}

func TestCounters_TransportErrorThenOK(t *testing.T) {
	var calls atomic.Int32

	s := newTestStorage(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			// Drop the connection before any response is written, so the
			// error surfaces from httpClient.Do.
			panic(http.ErrAbortHandler)
		}

		_, _ = w.Write([]byte(testBlobContent))
	})

	before := ReadCounters()

	require.NoError(t, getPackBlob(t, testlogging.Context(t), s, "psome-blob"))

	got := countersSince(before)
	require.Equal(t, int64(1), got.Transport)
	require.Equal(t, int64(1), got.Reads)
	// The client may resend an idempotent GET on a fresh connection after a
	// dropped one, so Requests counts our attempts, not the server's.
	require.Equal(t, int64(2), got.Requests)
}

func TestCounters_CancelledBeforeRequest(t *testing.T) {
	s := newTestStorage(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(testBlobContent))
	})

	ctx, cancel := context.WithCancel(testlogging.Context(t))
	cancel()

	before := ReadCounters()

	require.ErrorIs(t, getPackBlob(t, ctx, s, "psome-blob"), context.Canceled)
	require.Zero(t, countersSince(before).Transport)
}

func TestCounters_CancelledDuringBody(t *testing.T) {
	bodyStarted := make(chan struct{})

	s := newTestStorage(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte(testBlobContent))
		http.NewResponseController(w).Flush() //nolint:errcheck
		close(bodyStarted)

		<-r.Context().Done()
	})

	ctx, cancel := context.WithCancel(testlogging.Context(t))
	defer cancel()

	go func() {
		<-bodyStarted
		cancel()
	}()

	before := ReadCounters()

	require.Error(t, getPackBlob(t, ctx, s, "psome-blob"))

	got := countersSince(before)
	require.Equal(t, int64(1), got.Requests)
	require.Zero(t, got.Transport)
}

func TestCounters_NonPackBlobNotCounted(t *testing.T) {
	s := newTestStorage(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected CDN request for %v", r.URL.Path)
	})

	ctx := testlogging.Context(t)

	var data gather.WriteBuffer
	defer data.Close()

	data.Append([]byte(testBlobContent))
	require.NoError(t, s.PutBlob(ctx, "kopia.repository", data.Bytes(), blob.PutOptions{}))

	before := ReadCounters()

	require.NoError(t, getPackBlob(t, ctx, s, "kopia.repository"))
	require.Equal(t, Counters{}, countersSince(before))
}

func TestCounters_NotFoundAndInvalidRangeCountRequestOnly(t *testing.T) {
	for status, wantErr := range map[int]error{
		http.StatusNotFound:                     blob.ErrBlobNotFound,
		http.StatusRequestedRangeNotSatisfiable: blob.ErrInvalidRange,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			s := newTestStorage(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			})

			before := ReadCounters()

			require.ErrorIs(t, getPackBlob(t, testlogging.Context(t), s, "psome-blob"), wantErr)
			require.Equal(t, Counters{Reads: 1, Requests: 1}, countersSince(before))
		})
	}
}
