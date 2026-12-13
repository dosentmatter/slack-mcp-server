package transport

import (
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/time/rate"
)

// Environment variables for controlling requests sent to Slack.
//
// SLACK_MCP_REQUEST_INTERVAL is the minimum time between any two requests this process sends to
// Slack, across every client and every tool call (for example "1s" or "500ms"; a bare number is
// seconds). Unset or 0 means no limit. A value that cannot be parsed also means no limit, and
// logs a warning at startup.
//
// SLACK_MCP_REQUEST_LOG, when set to any value, logs one line per Slack request with the method,
// host, path and status. It never logs the query string, headers or body.
const (
	requestIntervalEnv = "SLACK_MCP_REQUEST_INTERVAL"
	requestLogEnv      = "SLACK_MCP_REQUEST_LOG"

	baseClientTimeout = 30 * time.Second
	// requestQueueAllowance is added to the client timeout while the limit is on. The client
	// timeout also covers the time a request waits for its turn, and the limiter rejects at once
	// any request whose turn would come after that deadline.
	requestQueueAllowance = 2 * time.Minute
)

var (
	sharedLimiterOnce sync.Once
	sharedLimiter     *rate.Limiter
)

// parseRequestInterval accepts a Go duration ("1s", "500ms") or a number of seconds ("0.5").
// It returns 0 for empty, zero or negative input, and ok=false when a non-empty value is invalid.
func parseRequestInterval(value string) (interval time.Duration, ok bool) {
	if value == "" {
		return 0, true
	}
	if d, err := time.ParseDuration(value); err == nil {
		if d < 0 {
			return 0, true
		}
		return d, true
	}
	if seconds, err := strconv.ParseFloat(value, 64); err == nil {
		if seconds <= 0 {
			return 0, true
		}
		return time.Duration(seconds * float64(time.Second)), true
	}
	return 0, false
}

// requestLimiter returns the process-wide limiter, or nil when no interval is configured. Every
// HTTP client built by ProvideHTTPClient shares it, so concurrent tool calls queue behind one
// another instead of each getting their own allowance.
func requestLimiter(logger *zap.Logger) *rate.Limiter {
	sharedLimiterOnce.Do(func() {
		sharedLimiter = newRequestLimiter(os.Getenv(requestIntervalEnv), logger)
	})
	return sharedLimiter
}

// newRequestLimiter builds a limiter from an interval setting, or returns nil for no limit.
func newRequestLimiter(value string, logger *zap.Logger) *rate.Limiter {
	interval, ok := parseRequestInterval(value)
	if !ok {
		logger.Warn("Ignoring invalid request interval, requests are not throttled",
			zap.String("env", requestIntervalEnv), zap.String("value", value))
		return nil
	}
	if interval <= 0 {
		return nil
	}
	logger.Info("Throttling requests to Slack", zap.Duration("interval", interval))
	return rate.NewLimiter(rate.Every(interval), 1)
}

// clientTimeout is the http.Client timeout. It grows by requestQueueAllowance while the limit is
// on, because the time spent waiting for a turn counts against it.
func clientTimeout(limiter *rate.Limiter) time.Duration {
	if limiter == nil {
		return baseClientTimeout
	}
	return baseClientTimeout + requestQueueAllowance
}

// requestControlTransport waits for the shared limiter before each request and optionally logs it.
type requestControlTransport struct {
	next        http.RoundTripper
	limiter     *rate.Limiter
	logRequests bool
	logger      *zap.Logger
}

func newRequestControlTransport(next http.RoundTripper, limiter *rate.Limiter, logRequests bool, logger *zap.Logger) http.RoundTripper {
	if limiter == nil && !logRequests {
		return next
	}
	return &requestControlTransport{next: next, limiter: limiter, logRequests: logRequests, logger: logger}
}

func (t *requestControlTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.limiter != nil {
		if err := t.limiter.Wait(req.Context()); err != nil {
			// A RoundTripper must close the request body even when it does not send the request.
			if req.Body != nil {
				_ = req.Body.Close()
			}
			t.logger.Warn("Slack request not sent: could not wait for the request limit",
				zap.String("method", req.Method),
				zap.String("host", req.URL.Host),
				zap.String("path", req.URL.Path),
				zap.Error(err))
			return nil, err
		}
	}

	start := time.Now()
	resp, err := t.next.RoundTrip(req)

	if t.logRequests {
		fields := []zap.Field{
			zap.String("method", req.Method),
			zap.String("host", req.URL.Host),
			zap.String("path", req.URL.Path),
			zap.Int64("elapsed_ms", time.Since(start).Milliseconds()),
		}
		if err != nil {
			t.logger.Info("Slack request failed", append(fields, zap.Error(err))...)
		} else {
			t.logger.Info("Slack request", append(fields, zap.Int("status", resp.StatusCode))...)
		}
	}
	return resp, err
}

// withRequestControl wraps next with the process-wide request limit and request log, if enabled.
func withRequestControl(next http.RoundTripper, logger *zap.Logger) http.RoundTripper {
	return newRequestControlTransport(next, requestLimiter(logger), os.Getenv(requestLogEnv) != "", logger)
}
