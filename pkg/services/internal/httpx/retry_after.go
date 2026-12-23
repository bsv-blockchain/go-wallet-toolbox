package httpx

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-resty/resty/v2"
)

// ParseRetryAfter parses a Retry-After header value: either an integer number of
// seconds or an HTTP date. ok is false when the header is absent, unparseable,
// negative, or a date that is not in the future (usually clock skew).
func ParseRetryAfter(header string) (_ time.Duration, ok bool) {
	header = strings.TrimSpace(header)
	if header == "" {
		return 0, false
	}
	if seconds, err := strconv.Atoi(header); err == nil {
		return time.Duration(seconds) * time.Second, seconds >= 0
	}
	if date, err := http.ParseTime(header); err == nil {
		until := time.Until(date)
		return until, until > 0
	}
	return 0, false
}

// retryAfterHeader makes resty wait the server's Retry-After hint on a 429 or 503.
// Returning 0 keeps resty's exponential backoff with jitter; resty clamps the hint
// to the client's [RetryWaitTime, RetryMaxWaitTime].
func retryAfterHeader(_ *resty.Client, res *resty.Response) (time.Duration, error) {
	if res == nil {
		return 0, nil
	}
	if res.StatusCode() != http.StatusTooManyRequests && res.StatusCode() != http.StatusServiceUnavailable {
		return 0, nil
	}
	if wait, ok := ParseRetryAfter(res.Header().Get("Retry-After")); ok {
		return wait, nil
	}
	return 0, nil
}
