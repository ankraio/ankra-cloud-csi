package cloud

import (
	"context"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// The API limits every credential to a number of requests a minute (600 for an API token unless the platform sets
// another) and answers 429 with Retry-After past it. Every answer to a customer operation carries the limit, what is
// left of the current window and when the window ends (X-RateLimit-Limit, -Remaining, -Reset).
//
// One driver token serves the controller and every node of a cluster. A busy CI cluster creates, attaches, detaches
// and deletes a volume for nearly every pipeline step; on 2026-11-29 that pushed ankra-ci-sto1's driver past 600 a
// minute, and since nothing paced or held back the calls, every refused call was retried at once by its own goroutine
// and by the CSI sidecars, and attaches failed for hours (ankra-oncc8w). The governor below makes the driver stay
// inside the limit instead of finding it with 429s.
const (
	// DefaultAssumedRequestsPerMinute is the credential limit assumed until the API reports one.
	DefaultAssumedRequestsPerMinute = 600
	// budgetShare is the share of the reported limit the governor spends. The rest is for the node plugins and anyone
	// else using the credential; X-RateLimit-Remaining catches them when they take more.
	budgetShare = 0.8
	// burstSeconds is how many seconds of budget may be spent at once after a quiet spell.
	burstSeconds = 5
	// writeReserveShare is the share of the burst that reads leave for writes: an attach, detach, create or delete
	// is never queued behind the polls and capacity reads of the same moment.
	writeReserveShare = 0.25
	// maximumRefusals is how many 429s one request takes before its answer is handed back.
	maximumRefusals = 8
	// maximumPause bounds one pause: X-RateLimit-Reset is the server's clock, and a skewed clock must not stop the
	// driver for longer than a window.
	maximumPause = 65 * time.Second
)

// rateGovernor is an http.RoundTripper that paces requests with a token bucket sized from the credential's limit,
// pauses every request when the API says the window is spent, and sends a request the API refused with 429 again once
// the pause is over. The API refuses a request over the limit before it does anything, so sending it again is safe
// for every method.
//
// It also bounds each attempt (the request and the reading of its body) with attemptTimeout. http.Client's own
// Timeout would count the time a request waits for the budget, so the client is built without one.
type rateGovernor struct {
	next           http.RoundTripper
	attemptTimeout time.Duration
	logger         *slog.Logger
	now            func() time.Time
	sleep          func(ctx context.Context, duration time.Duration) error
	jitter         func(maximum time.Duration) time.Duration

	mutex sync.Mutex
	// configuredPerMinute, when set, is the budget whatever the API reports.
	configuredPerMinute float64
	perSecond           float64
	burst               float64
	tokens              float64
	refilledAt          time.Time
	// pausedUntil holds every request back: a 429's Retry-After, or the end of a window that is spent.
	pausedUntil time.Time
	// reportedLimit is the last X-RateLimit-Limit seen; 0 before the first answer that carries one.
	reportedLimit int
	refusals      int64
}

func newRateGovernor(next http.RoundTripper, requestsPerMinute int, attemptTimeout time.Duration, logger *slog.Logger) *rateGovernor {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	governor := &rateGovernor{next: next, attemptTimeout: attemptTimeout, logger: logger, now: time.Now, sleep: sleepContext,
		jitter: func(maximum time.Duration) time.Duration {
			if maximum <= 0 {
				return 0
			}
			return time.Duration(rand.Int64N(int64(maximum)))
		}}
	budget := DefaultAssumedRequestsPerMinute * budgetShare
	if requestsPerMinute > 0 {
		governor.configuredPerMinute = float64(requestsPerMinute)
		budget = governor.configuredPerMinute
	}
	governor.setBudget(budget)
	governor.tokens = governor.burst
	return governor
}

// setBudget sizes the bucket for requests a minute. The caller holds the mutex or owns the governor.
func (governor *rateGovernor) setBudget(perMinute float64) {
	governor.perSecond = perMinute / 60
	governor.burst = math.Max(1, governor.perSecond*burstSeconds)
	governor.tokens = math.Min(governor.tokens, governor.burst)
}

// readReserve is the part of the bucket a read leaves to writes: a quarter of the burst, and never so much that a read
// needs more than the bucket holds (a budget of a few requests a minute has a burst of one).
func (governor *rateGovernor) readReserve() float64 {
	return math.Max(0, math.Min(governor.burst*writeReserveShare, governor.burst-1))
}

func sleepContext(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func isWrite(method string) bool {
	return method != http.MethodGet && method != http.MethodHead
}

// admit waits until the request may be sent: no pause is in force and the bucket holds a token, beyond the write
// reserve for a read.
func (governor *rateGovernor) admit(ctx context.Context, write bool) error {
	for {
		governor.mutex.Lock()
		now := governor.now()
		if governor.refilledAt.IsZero() {
			governor.refilledAt = now
		}
		governor.tokens = math.Min(governor.burst, governor.tokens+now.Sub(governor.refilledAt).Seconds()*governor.perSecond)
		governor.refilledAt = now
		var wait time.Duration
		if now.Before(governor.pausedUntil) {
			wait = governor.pausedUntil.Sub(now)
		} else {
			needed := 1.0
			if !write {
				needed += governor.readReserve()
			}
			if governor.tokens >= needed {
				governor.tokens--
				governor.mutex.Unlock()
				return nil
			}
			wait = time.Duration((needed - governor.tokens) / governor.perSecond * float64(time.Second))
		}
		governor.mutex.Unlock()
		if sleepError := governor.sleep(ctx, max(wait, time.Millisecond)); sleepError != nil {
			return sleepError
		}
	}
}

// RoundTrip sends the request within the budget and again after each 429, at most maximumRefusals times.
func (governor *rateGovernor) RoundTrip(request *http.Request) (*http.Response, error) {
	ctx := request.Context()
	write := isWrite(request.Method)
	for refusals := 0; ; refusals++ {
		if admitError := governor.admit(ctx, write); admitError != nil {
			// A RoundTripper closes the body even when it fails; after the first attempt the transport has closed it.
			if refusals == 0 && request.Body != nil {
				_ = request.Body.Close()
			}
			return nil, admitError
		}
		attempt := request
		if refusals > 0 {
			rewound, rewindError := rewind(request)
			if rewindError != nil {
				return nil, rewindError
			}
			attempt = rewound
		}
		var attemptCtx context.Context
		var cancel context.CancelFunc
		if governor.attemptTimeout > 0 {
			attemptCtx, cancel = context.WithTimeout(ctx, governor.attemptTimeout)
		} else {
			attemptCtx, cancel = context.WithCancel(ctx)
		}
		response, sendError := governor.next.RoundTrip(attempt.WithContext(attemptCtx))
		if sendError != nil {
			cancel()
			return nil, sendError
		}
		governor.observe(response)
		if response.StatusCode != http.StatusTooManyRequests || refusals+1 >= maximumRefusals || !canRewind(request) {
			response.Body = &cancelOnClose{ReadCloser: response.Body, cancel: cancel}
			return response, nil
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
		_ = response.Body.Close()
		cancel()
	}
}

// observe follows the window the API reports and pauses every request on a 429 or a spent window.
func (governor *rateGovernor) observe(response *http.Response) {
	limit, hasLimit := headerInt(response.Header, "X-RateLimit-Limit")
	remaining, hasRemaining := headerInt(response.Header, "X-RateLimit-Remaining")
	reset, hasReset := headerInt(response.Header, "X-RateLimit-Reset")
	governor.mutex.Lock()
	defer governor.mutex.Unlock()
	now := governor.now()
	if hasLimit && limit > 0 && limit != governor.reportedLimit {
		governor.reportedLimit = limit
		if governor.configuredPerMinute == 0 {
			governor.setBudget(float64(limit) * budgetShare)
		}
		governor.logger.Info("the API reports the credential's rate limit", "requests_per_minute", limit,
			"budget_per_minute", int(governor.perSecond*60))
	}
	windowEnd := time.Time{}
	if hasReset && reset > 0 {
		windowEnd = time.Unix(int64(reset), 0)
		if windowEnd.Sub(now) > maximumPause {
			windowEnd = now.Add(maximumPause)
		}
	}
	if response.StatusCode == http.StatusTooManyRequests {
		pause := time.Second
		if seconds, hasRetryAfter := headerInt(response.Header, "Retry-After"); hasRetryAfter && seconds >= 0 {
			pause = time.Duration(seconds) * time.Second
		} else if windowEnd.After(now) {
			pause = windowEnd.Sub(now)
		}
		pause = min(pause, maximumPause)
		// Every request waiting on the pause starts again at once when it ends; the jitter spreads them out.
		until := now.Add(pause + governor.jitter(pause/4+250*time.Millisecond))
		governor.refusals++
		if until.After(governor.pausedUntil) {
			if !now.Before(governor.pausedUntil) {
				governor.logger.Warn("the API refused a call over the credential's rate limit; every call waits",
					"retry_after", pause, "limit", governor.reportedLimit, "refusals", governor.refusals)
			}
			governor.pausedUntil = until
		}
		governor.tokens = 0
		return
	}
	// The window is spent when what is left would not even cover a burst's reserve: someone else using the credential
	// took it, or the API counts differently. Wait for the next window rather than spend the last requests on reads.
	if hasRemaining && hasLimit && limit > 0 && windowEnd.After(now) {
		lowWater := max(2, limit/50)
		if remaining <= lowWater && windowEnd.After(governor.pausedUntil) {
			governor.logger.Warn("the credential's rate limit window is nearly spent; every call waits for the next one",
				"remaining", remaining, "limit", limit, "window_ends", windowEnd)
			governor.pausedUntil = windowEnd.Add(governor.jitter(500 * time.Millisecond))
		}
	}
}

func headerInt(header http.Header, name string) (int, bool) {
	value := header.Get(name)
	if value == "" {
		return 0, false
	}
	parsed, parseError := strconv.Atoi(value)
	if parseError != nil {
		return 0, false
	}
	return parsed, true
}

func canRewind(request *http.Request) bool {
	return request.Body == nil || request.Body == http.NoBody || request.GetBody != nil
}

// rewind is the request again with a fresh body.
func rewind(request *http.Request) (*http.Request, error) {
	again := request.Clone(request.Context())
	if request.Body == nil || request.Body == http.NoBody {
		return again, nil
	}
	body, bodyError := request.GetBody()
	if bodyError != nil {
		return nil, bodyError
	}
	again.Body = body
	return again, nil
}

// cancelOnClose ends an attempt's context once its body is read and closed, so the attempt timeout covers the body
// without cutting it off.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (body *cancelOnClose) Close() error {
	closeError := body.ReadCloser.Close()
	body.cancel()
	return closeError
}
