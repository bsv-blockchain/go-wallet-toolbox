package httpx

import (
	"net/http"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRetryAfter(t *testing.T) {
	tests := map[string]struct {
		header string
		want   time.Duration
		ok     bool
	}{
		"seconds":             {header: " 7 ", want: 7 * time.Second, ok: true},
		"zero seconds":        {header: "0", want: 0, ok: true},
		"absent":              {header: "", ok: false},
		"negative":            {header: "-3", ok: false},
		"garbage":             {header: "soon", ok: false},
		"http date in future": {header: time.Now().Add(time.Hour).UTC().Format(http.TimeFormat), want: time.Hour, ok: true},
		"http date in past":   {header: time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat), ok: false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := ParseRetryAfter(tc.header)
			assert.Equal(t, tc.ok, ok)
			if tc.ok {
				assert.InDelta(t, tc.want, got, float64(time.Second))
			}
		})
	}
}

func TestRetryAfterHeader(t *testing.T) {
	response := func(status int, retryAfter string) *resty.Response {
		header := http.Header{}
		header.Set("Retry-After", retryAfter)
		return &resty.Response{RawResponse: &http.Response{StatusCode: status, Header: header}}
	}

	tests := map[string]struct {
		res  *resty.Response
		want time.Duration
	}{
		"429 with hint":              {res: response(http.StatusTooManyRequests, "4"), want: 4 * time.Second},
		"503 with hint":              {res: response(http.StatusServiceUnavailable, "2"), want: 2 * time.Second},
		"429 without hint backs off": {res: response(http.StatusTooManyRequests, ""), want: 0},
		"500 ignores the hint":       {res: response(http.StatusInternalServerError, "4"), want: 0},
		"no response":                {res: nil, want: 0},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := retryAfterHeader(nil, tc.res)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
