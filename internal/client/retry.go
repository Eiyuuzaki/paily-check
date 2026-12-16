package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

type permanent string

func (e permanent) Error() string { return string(e) }

type statusError int

func (e statusError) Error() string { return fmt.Sprintf("core HTTP %d", int(e)) }

// Retry transport interruptions and transient HTTP failures, not a rejected
// measurement, expired lease, bad credentials or a rejected redirect.
func Retryable(err error) bool {
	var code statusError
	var invalid permanent
	switch {
	case err == nil, errors.Is(err, context.Canceled), errors.As(err, &invalid):
		return false
	case errors.As(err, &code):
		return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests ||
			code == http.StatusTooEarly || (code >= 500 && code < 600 && code != 501 && code != 505)
	default:
		return true
	}
}
