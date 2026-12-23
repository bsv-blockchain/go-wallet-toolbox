package wdk

import "errors"

// ErrBroadcastRateLimited reports that a broadcast was not taken because the wallet is over
// the broadcaster's rate limit (HTTP 429). It says nothing about the transaction, which
// stays waiting to be sent.
var ErrBroadcastRateLimited = errors.New("broadcaster rate limit exceeded")

// RateLimited reports that the transaction was not posted because of the broadcaster's rate
// limit: it is still waiting to be sent and has no outcome to report yet.
func (r *ReviewActionResult) RateLimited() bool {
	if r.Status != ReviewActionResultStatusServiceError {
		return false
	}
	for _, err := range r.Errors {
		if errors.Is(err, ErrBroadcastRateLimited) {
			return true
		}
	}
	return false
}
