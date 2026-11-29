package cloud

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeClock is the governor's clock: sleeping moves it on at once and adds up how long the governor waited.
type fakeClock struct {
	mutex sync.Mutex
	now   time.Time
	slept time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Unix(1_800_000_000, 0)} }

func (clock *fakeClock) Now() time.Time {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	return clock.now
}

func (clock *fakeClock) Sleep(ctx context.Context, duration time.Duration) error {
	clock.mutex.Lock()
	clock.now = clock.now.Add(duration)
	clock.slept += duration
	clock.mutex.Unlock()
	return ctx.Err()
}

func (clock *fakeClock) Slept() time.Duration {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	return clock.slept
}

func testGovernor(next http.RoundTripper, requestsPerMinute int, clock *fakeClock) *rateGovernor {
	governor := newRateGovernor(next, requestsPerMinute, time.Minute, nil)
	governor.now, governor.sleep = clock.Now, clock.Sleep
	governor.jitter = func(time.Duration) time.Duration { return 0 }
	return governor
}

// scriptedTransport answers request i with answers[i], the last answer again once they run out, and keeps each
// request's body.
type scriptedTransport struct {
	mutex   sync.Mutex
	answers []func() *http.Response
	bodies  []string
}

func (transport *scriptedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.mutex.Lock()
	defer transport.mutex.Unlock()
	body := ""
	if request.Body != nil {
		content, _ := io.ReadAll(request.Body)
		body = string(content)
	}
	index := min(len(transport.bodies), len(transport.answers)-1)
	transport.bodies = append(transport.bodies, body)
	return transport.answers[index](), nil
}

func (transport *scriptedTransport) Requests() int {
	transport.mutex.Lock()
	defer transport.mutex.Unlock()
	return len(transport.bodies)
}

func answer(statusCode int, headers map[string]string) func() *http.Response {
	return func() *http.Response {
		header := http.Header{}
		for name, value := range headers {
			header.Set(name, value)
		}
		return &http.Response{StatusCode: statusCode, Header: header, Body: io.NopCloser(strings.NewReader(`{}`))}
	}
}

func send(t *testing.T, governor *rateGovernor, method string, body string) *http.Response {
	t.Helper()
	var payload io.Reader
	if body != "" {
		payload = bytes.NewReader([]byte(body))
	}
	request, requestError := http.NewRequestWithContext(context.Background(), method, "https://api.test/v1/storages", payload)
	if requestError != nil {
		t.Fatalf("request: %v", requestError)
	}
	response, sendError := governor.RoundTrip(request)
	if sendError != nil {
		t.Fatalf("RoundTrip: %v", sendError)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	return response
}

func TestARequestRefusedWith429IsSentAgainOnceRetryAfterHasPassed(t *testing.T) {
	clock := newFakeClock()
	transport := &scriptedTransport{answers: []func() *http.Response{
		answer(http.StatusTooManyRequests, map[string]string{"Retry-After": "3"}),
		answer(http.StatusAccepted, nil),
	}}
	governor := testGovernor(transport, 0, clock)
	response := send(t, governor, http.MethodPost, `{"server_id":"srv-1"}`)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status %d, want the answer to the second attempt", response.StatusCode)
	}
	if transport.Requests() != 2 || transport.bodies[1] != `{"server_id":"srv-1"}` {
		t.Fatalf("attempts %d, bodies %q: the refused request must be sent again with its body", transport.Requests(), transport.bodies)
	}
	if clock.Slept() < 3*time.Second {
		t.Fatalf("waited %s before sending again, want at least Retry-After (3s)", clock.Slept())
	}
}

func TestA429PausesEveryRequestNotOnlyTheRefusedOne(t *testing.T) {
	clock := newFakeClock()
	transport := &scriptedTransport{answers: []func() *http.Response{
		answer(http.StatusTooManyRequests, map[string]string{"Retry-After": "0"}),
		answer(http.StatusOK, nil),
	}}
	governor := testGovernor(transport, 0, clock)
	governor.observe(answer(http.StatusTooManyRequests, map[string]string{"Retry-After": "7"})())
	send(t, governor, http.MethodGet, "")
	if clock.Slept() < 7*time.Second {
		t.Fatalf("a request after another one's 429 waited %s, want the 7s pause", clock.Slept())
	}
}

func TestThe429IsHandedBackAfterTheMaximumNumberOfRefusals(t *testing.T) {
	clock := newFakeClock()
	transport := &scriptedTransport{answers: []func() *http.Response{answer(http.StatusTooManyRequests, map[string]string{"Retry-After": "1"})}}
	governor := testGovernor(transport, 0, clock)
	if response := send(t, governor, http.MethodGet, ""); response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429 once the attempts are spent", response.StatusCode)
	}
	if transport.Requests() != maximumRefusals {
		t.Fatalf("attempts %d, want %d", transport.Requests(), maximumRefusals)
	}
}

func TestRequestsArePacedToTheShareOfTheReportedLimit(t *testing.T) {
	clock := newFakeClock()
	// 60 a minute: the budget is 48 a minute (0.8 a second) with a burst of 4.
	transport := &scriptedTransport{answers: []func() *http.Response{answer(http.StatusOK, map[string]string{"X-RateLimit-Limit": "60"})}}
	governor := testGovernor(transport, 0, clock)
	for range 21 {
		send(t, governor, http.MethodGet, "")
	}
	// The first request learns the limit. Of the 20 reads after it, three fit in the burst above the write reserve,
	// and each of the other seventeen waits for 1/0.8 s.
	if slept := clock.Slept(); slept < 20*time.Second || slept > 23*time.Second {
		t.Fatalf("21 requests at 48 a minute waited %s, want about 21s", slept)
	}
}

func TestReadsLeaveAReserveForWrites(t *testing.T) {
	clock := newFakeClock()
	// 60 a minute configured: one a second, a burst of 5, of which 1.25 are kept for writes.
	governor := testGovernor(&scriptedTransport{answers: []func() *http.Response{answer(http.StatusOK, nil)}}, 60, clock)
	governor.tokens, governor.refilledAt = 1.5, clock.Now()
	if admitError := governor.admit(context.Background(), true); admitError != nil || clock.Slept() != 0 {
		t.Fatalf("a write with 1.5 tokens waited %s (%v), want none", clock.Slept(), admitError)
	}
	governor.tokens = 1.5
	if admitError := governor.admit(context.Background(), false); admitError != nil {
		t.Fatalf("admit: %v", admitError)
	}
	if slept := clock.Slept(); slept < 700*time.Millisecond || slept > 800*time.Millisecond {
		t.Fatalf("a read with 1.5 tokens waited %s, want 0.75s until 2.25 tokens", slept)
	}
}

func TestASpentWindowHoldsEveryRequestUntilTheNextOne(t *testing.T) {
	clock := newFakeClock()
	reset := strconv.FormatInt(clock.Now().Add(10*time.Second).Unix(), 10)
	transport := &scriptedTransport{answers: []func() *http.Response{
		answer(http.StatusOK, map[string]string{"X-RateLimit-Limit": "600", "X-RateLimit-Remaining": "3", "X-RateLimit-Reset": reset}),
		answer(http.StatusOK, map[string]string{"X-RateLimit-Limit": "600", "X-RateLimit-Remaining": "599"}),
	}}
	governor := testGovernor(transport, 0, clock)
	send(t, governor, http.MethodGet, "")
	send(t, governor, http.MethodGet, "")
	if slept := clock.Slept(); slept < 10*time.Second || slept > 11*time.Second {
		t.Fatalf("with 3 of 600 left the next request waited %s, want the 10s to the window's end", slept)
	}
}

func TestTheClientSendsARequestAgainAfterA429(t *testing.T) {
	var mutex sync.Mutex
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mutex.Lock()
		attempts++
		attempt := attempts
		mutex.Unlock()
		writer.Header().Set("X-RateLimit-Limit", "600")
		if attempt == 1 {
			writer.Header().Set("Retry-After", "0")
			writer.Header().Set("Content-Type", "application/problem+json")
			writer.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(writer, `{"title":"Too Many Requests","detail":"this credential may make 600 requests a minute"}`)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"storage":`+storageJSON+`}`)
	}))
	t.Cleanup(server.Close)
	client, clientError := NewClient(Configuration{Endpoint: server.URL, Token: "act_test", Timeout: 5 * time.Second})
	if clientError != nil {
		t.Fatalf("NewClient: %v", clientError)
	}
	volume, getError := client.GetVolume(context.Background(), "vol-1")
	if getError != nil || volume.Title != "pvc-1" {
		t.Fatalf("GetVolume after a 429: %v %+v", getError, volume)
	}
	mutex.Lock()
	defer mutex.Unlock()
	if attempts != 2 {
		t.Fatalf("attempts %d, want 2", attempts)
	}
}

func TestASmallBudgetStillAdmitsReads(t *testing.T) {
	clock := newFakeClock()
	// 10 a minute: a burst of one, so a read cannot also keep a reserve for writes.
	transport := &scriptedTransport{answers: []func() *http.Response{answer(http.StatusOK, nil)}}
	governor := testGovernor(transport, 10, clock)
	for range 3 {
		send(t, governor, http.MethodGet, "")
	}
	if slept := clock.Slept(); slept > 13*time.Second {
		t.Fatalf("three reads at 10 a minute waited %s, want about 12s", slept)
	}
}
