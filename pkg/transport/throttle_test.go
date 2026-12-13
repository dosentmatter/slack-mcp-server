package transport

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/time/rate"
)

type recordingTripper struct {
	mu    sync.Mutex
	times []time.Time
	calls int
}

func (r *recordingTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.times = append(r.times, time.Now())
	return &http.Response{StatusCode: http.StatusOK, Request: req}, nil
}

// closeTrackingBody records whether Close was called.
type closeTrackingBody struct {
	io.Reader
	closed bool
}

func (b *closeTrackingBody) Close() error {
	b.closed = true
	return nil
}

func newRequest(ctx context.Context, rawURL string) (*http.Request, error) {
	return http.NewRequestWithContext(ctx, http.MethodPost, rawURL, nil)
}

func mustRequest(t *testing.T, ctx context.Context, rawURL string) *http.Request {
	t.Helper()
	req, err := newRequest(ctx, rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestParseRequestInterval(t *testing.T) {
	cases := []struct {
		input  string
		want   time.Duration
		wantOK bool
	}{
		{"", 0, true},
		{"1s", time.Second, true},
		{"500ms", 500 * time.Millisecond, true},
		{"0.5", 500 * time.Millisecond, true},
		{"2", 2 * time.Second, true},
		{"0", 0, true},
		{"0s", 0, true},
		{"-1s", 0, true},
		{"-3", 0, true},
		{"junk", 0, false},
		{"1 s", 0, false},
		{"1sec", 0, false},
	}
	for _, tc := range cases {
		got, ok := parseRequestInterval(tc.input)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("parseRequestInterval(%q) = (%v, %v), want (%v, %v)", tc.input, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestNewRequestLimiterWarnsOnInvalidValue(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core)

	if lim := newRequestLimiter("1sec", logger); lim != nil {
		t.Error("an invalid interval must not enable the limiter")
	}
	warnings := logs.FilterLevelExact(zapcore.WarnLevel).All()
	if len(warnings) != 1 || warnings[0].ContextMap()["value"] != "1sec" {
		t.Errorf("expected one warning naming the bad value, got %v", logs.All())
	}

	if lim := newRequestLimiter("", logger); lim != nil {
		t.Error("an unset interval must leave the limiter off")
	}
	if lim := newRequestLimiter("250ms", logger); lim == nil {
		t.Error("a valid interval must enable the limiter")
	}
}

func TestClientTimeoutGrowsWhileThrottling(t *testing.T) {
	if got := clientTimeout(nil); got != baseClientTimeout {
		t.Errorf("without a limiter the timeout is %v, want %v", got, baseClientTimeout)
	}
	if got := clientTimeout(rate.NewLimiter(rate.Every(time.Second), 1)); got != baseClientTimeout+requestQueueAllowance {
		t.Errorf("with a limiter the timeout is %v, want %v", got, baseClientTimeout+requestQueueAllowance)
	}
}

// Requests from separate transports that share one limiter must be spaced by the interval,
// even when they start at the same moment (this is the multiple-agents case).
func TestSharedLimiterSpacesConcurrentRequests(t *testing.T) {
	const interval = 80 * time.Millisecond
	limiter := rate.NewLimiter(rate.Every(interval), 1)
	inner := &recordingTripper{}
	first := newRequestControlTransport(inner, limiter, false, zap.NewNop())
	second := newRequestControlTransport(inner, limiter, false, zap.NewNop())

	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rt := first
			if i%2 == 1 {
				rt = second
			}
			req, err := newRequest(context.Background(), "https://slack.test/api/search.messages")
			if err == nil {
				_, err = rt.RoundTrip(req)
			}
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("request failed: %v", err)
	}

	times := append([]time.Time(nil), inner.times...)
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	if len(times) != 6 {
		t.Fatalf("expected 6 requests to reach the inner transport, got %d", len(times))
	}
	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap < interval-15*time.Millisecond {
			t.Errorf("requests %d and %d were %v apart, want at least about %v", i-1, i, gap, interval)
		}
	}
}

// A request whose turn would come after its deadline is rejected without being sent, and its
// body is closed.
func TestRequestBeyondDeadlineIsRejectedAndBodyClosed(t *testing.T) {
	limiter := rate.NewLimiter(rate.Every(time.Hour), 1)
	inner := &recordingTripper{}
	core, logs := observer.New(zapcore.WarnLevel)
	rt := newRequestControlTransport(inner, limiter, false, zap.New(core))

	if _, err := rt.RoundTrip(mustRequest(t, context.Background(), "https://slack.test/first")); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	body := &closeTrackingBody{Reader: strings.NewReader("x")}
	req := mustRequest(t, ctx, "https://slack.test/second")
	req.Body = body
	if _, err := rt.RoundTrip(req); err == nil {
		t.Fatal("expected an error when the turn comes after the request deadline")
	}
	if inner.calls != 1 {
		t.Errorf("the rejected request reached Slack: %d inner calls, want 1", inner.calls)
	}
	if !body.closed {
		t.Error("the rejected request's body was not closed")
	}
	if logs.Len() != 1 {
		t.Errorf("expected one warning about the rejected request, got %d", logs.Len())
	}
}

// A caller that gives up while actually waiting for its turn is released promptly and its
// request is not sent.
func TestCancellationWhileWaitingReleasesCaller(t *testing.T) {
	limiter := rate.NewLimiter(rate.Every(300*time.Millisecond), 1)
	inner := &recordingTripper{}
	rt := newRequestControlTransport(inner, limiter, false, zap.NewNop())

	if _, err := rt.RoundTrip(mustRequest(t, context.Background(), "https://slack.test/first")); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := rt.RoundTrip(mustRequest(t, ctx, "https://slack.test/second"))
		done <- err
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Error("expected an error after cancelling the wait")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("the cancelled caller was still waiting for its turn")
	}
	if inner.calls != 1 {
		t.Errorf("the cancelled request reached Slack: %d inner calls, want 1", inner.calls)
	}
}

func TestNoLimiterAndNoLogReturnsInnerTransport(t *testing.T) {
	inner := &recordingTripper{}
	if got := newRequestControlTransport(inner, nil, false, zap.NewNop()); got != http.RoundTripper(inner) {
		t.Error("expected the inner transport to be returned unwrapped when throttling and logging are off")
	}
}

func TestRequestLogOmitsQueryAndBody(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	rt := newRequestControlTransport(&recordingTripper{}, nil, true, zap.New(core))

	secretURL := "https://slack.test/api/search.messages?token=xoxc-secret&query=hello"
	if _, err := rt.RoundTrip(mustRequest(t, context.Background(), secretURL)); err != nil {
		t.Fatal(err)
	}

	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("expected 1 log entry, got %d", len(entries))
	}
	fields := entries[0].ContextMap()
	if fields["method"] != http.MethodPost || fields["host"] != "slack.test" || fields["path"] != "/api/search.messages" {
		t.Errorf("unexpected fields: %v", fields)
	}
	if fields["status"] != int64(http.StatusOK) {
		t.Errorf("status = %v, want 200", fields["status"])
	}
	for key, value := range fields {
		if s, ok := value.(string); ok {
			if u, err := url.Parse(s); err == nil && u.RawQuery != "" {
				t.Errorf("field %q contains a query string: %q", key, s)
			}
			if strings.Contains(s, "xoxc-secret") || strings.Contains(s, "hello") {
				t.Errorf("field %q leaks request data: %q", key, s)
			}
		}
	}
}
