package proxy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"time"
)

func shouldRetry(method string, statuses []int, resp *http.Response, err error) bool {
	switch method {
	case "GET", "HEAD", "PUT", "DELETE", "OPTIONS":
		return err != nil || slices.Contains(statuses, resp.StatusCode)
	case "POST", "PATCH":
		// EOF or a read timeout is ambiguous: the upstream may have committed.
		var op *net.OpError
		return errors.As(err, &op) && op.Op == "dial" && !op.Timeout()
	}
	return false
}

func waitForRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
