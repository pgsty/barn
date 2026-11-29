// Package webclient builds Barn's outbound HTTP clients and shared redirect and
// retry policies. Every download — images, catalogs, socket_vmnet, macOS
// restore images, and release checks — honors the standard proxy environment
// (HTTP_PROXY, HTTPS_PROXY, ALL_PROXY, NO_PROXY) through an explicit transport
// rather than the mutable process-global default.
package webclient

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"golang.org/x/net/http/httpproxy"
)

const maxRetryAfterSeconds = 31

func transport() *http.Transport {
	config := httpproxy.FromEnvironment()
	fallback := os.Getenv("ALL_PROXY")
	if fallback == "" {
		fallback = os.Getenv("all_proxy")
	}
	if config.HTTPProxy == "" {
		config.HTTPProxy = fallback
	}
	if config.HTTPSProxy == "" {
		config.HTTPSProxy = fallback
	}
	selectProxy := config.ProxyFunc()
	proxy := func(request *http.Request) (*url.URL, error) { return selectProxy(request.URL) }
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Transport{Proxy: proxy}
	}
	cloned := base.Clone()
	cloned.Proxy = proxy
	return cloned
}

// New returns a proxy-aware client with one overall request timeout.
func New(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: transport()}
}

// NewStreaming returns a proxy-aware client with no overall request deadline
// and an explicit response-header timeout for large streamed downloads.
func NewStreaming(responseHeaderTimeout time.Duration) *http.Client {
	tr := transport()
	tr.ResponseHeaderTimeout = responseHeaderTimeout
	return &http.Client{Transport: tr}
}

// NewWithRedirectPolicy is New plus a redirect gate.
func NewWithRedirectPolicy(timeout time.Duration, policy func(*http.Request, []*http.Request) error) *http.Client {
	client := New(timeout)
	client.CheckRedirect = policy
	return client
}

// CloneWithRedirectPolicy shallow-copies base and chains policy ahead of any
// existing CheckRedirect on base without mutating the caller's client.
func CloneWithRedirectPolicy(base *http.Client, policy func(*http.Request, []*http.Request) error) *http.Client {
	if base == nil {
		base = New(0)
	}
	cloned := *base
	previous := base.CheckRedirect
	cloned.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if policy != nil {
			if err := policy(request, via); err != nil {
				return err
			}
		}
		if previous != nil {
			return previous(request, via)
		}
		return nil
	}
	return &cloned
}

// NoDowngradeRedirectPolicy bounds redirect count to maxRedirects, permits only
// HTTP(S) targets, and rejects HTTPS-to-HTTP downgrades at any hop.
func NoDowngradeRedirectPolicy(maxRedirects int, label string) func(*http.Request, []*http.Request) error {
	return func(request *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects || (request.URL.Scheme != "http" && request.URL.Scheme != "https") {
			return fmt.Errorf("%s redirect scheme is invalid or exceeds %d hops", label, maxRedirects)
		}
		for _, prior := range via {
			if prior.URL.Scheme == "https" && request.URL.Scheme != "https" {
				return fmt.Errorf("%s redirect attempts an HTTPS downgrade", label)
			}
		}
		return nil
	}
}

// HTTPSRedirectPolicy bounds redirect count to maxRedirects and requires every
// redirect target to use HTTPS.
func HTTPSRedirectPolicy(maxRedirects int, label string) func(*http.Request, []*http.Request) error {
	return func(request *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects {
			return fmt.Errorf("too many %s redirects", label)
		}
		if request.URL.Scheme != "https" {
			return fmt.Errorf("%s redirect is not HTTPS", label)
		}
		return nil
	}
}

// RetryableStatus reports whether an HTTP status code represents a transient
// failure worth retrying.
func RetryableStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// RetryDelay merges a base backoff duration with an optional Retry-After header
// (integer seconds capped at 31s so callers can detect >30s cooldowns, or an
// HTTP-date timestamp).
func RetryDelay(base time.Duration, retryAfter string) time.Duration {
	delay := base
	if retryAfter == "" {
		return delay
	}
	if seconds, err := strconv.Atoi(retryAfter); err == nil && seconds >= 0 {
		return max(delay, time.Duration(min(seconds, maxRetryAfterSeconds))*time.Second)
	}
	if date, err := http.ParseTime(retryAfter); err == nil {
		return max(delay, time.Until(date))
	}
	return delay
}

// WaitRetry blocks until delay elapses or ctx is canceled.
func WaitRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
