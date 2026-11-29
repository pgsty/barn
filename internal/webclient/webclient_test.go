package webclient

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestProxyEnvironment(t *testing.T) {
	for _, test := range []struct {
		name, target, want string
		env                map[string]string
	}{
		{"all", "https://repo.pigsty.io/barn", "socks5://127.0.0.1:1080", map[string]string{"ALL_PROXY": "socks5://127.0.0.1:1080"}},
		{"lowercase", "http://example.com", "http://proxy.example:8080", map[string]string{"all_proxy": "http://proxy.example:8080"}},
		{"scheme wins", "https://example.com", "http://https-proxy:8080", map[string]string{"ALL_PROXY": "socks5://127.0.0.1:1080", "HTTPS_PROXY": "http://https-proxy:8080"}},
		{"excluded domain", "https://repo.pigsty.io/barn", "", map[string]string{"ALL_PROXY": "socks5://127.0.0.1:1080", "NO_PROXY": "pigsty.io"}},
		{"excluded network", "https://10.10.10.10", "", map[string]string{"ALL_PROXY": "socks5://127.0.0.1:1080", "NO_PROXY": "10.0.0.0/8"}},
		{"localhost", "http://127.0.0.1:8080", "", map[string]string{"ALL_PROXY": "socks5://127.0.0.1:1080"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy", "REQUEST_METHOD"} {
				t.Setenv(key, "")
			}
			for key, value := range test.env {
				t.Setenv(key, value)
			}
			client := New(42 * time.Second)
			if client.Timeout != 42*time.Second {
				t.Fatal("timeout changed")
			}
			request, err := http.NewRequest(http.MethodGet, test.target, nil)
			if err != nil {
				t.Fatal(err)
			}
			proxy, err := client.Transport.(*http.Transport).Proxy(request)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if proxy != nil {
				got = proxy.String()
			}
			if got != test.want {
				t.Fatalf("proxy = %q, want %q", got, test.want)
			}
		})
	}
}

func TestNewWithRedirectPolicy(t *testing.T) {
	sentinel := errors.New("refused")
	client := NewWithRedirectPolicy(time.Minute, func(*http.Request, []*http.Request) error { return sentinel })
	if client.Timeout != time.Minute || client.Transport.(*http.Transport).Proxy == nil {
		t.Fatalf("client = %#v", client)
	}
	if err := client.CheckRedirect(nil, nil); !errors.Is(err, sentinel) {
		t.Fatalf("redirect policy: %v", err)
	}
}

func TestNewStreaming(t *testing.T) {
	client := NewStreaming(45 * time.Second)
	if client.Timeout != 0 {
		t.Fatalf("streaming timeout = %v, want 0", client.Timeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout != 45*time.Second || tr.Proxy == nil {
		t.Fatalf("transport = %#v", client.Transport)
	}
}

func TestCloneWithRedirectPolicyPreservesBase(t *testing.T) {
	baseCalled := false
	base := New(10 * time.Second)
	base.CheckRedirect = func(*http.Request, []*http.Request) error {
		baseCalled = true
		return nil
	}
	policyCalled := false
	cloned := CloneWithRedirectPolicy(base, func(*http.Request, []*http.Request) error {
		policyCalled = true
		return nil
	})
	if err := cloned.CheckRedirect(&http.Request{}, nil); err != nil {
		t.Fatal(err)
	}
	if !policyCalled || !baseCalled {
		t.Fatalf("policyCalled=%v baseCalled=%v, want both true", policyCalled, baseCalled)
	}
	policyCalled = false
	if err := base.CheckRedirect(&http.Request{}, nil); err != nil {
		t.Fatal(err)
	}
	if policyCalled {
		t.Fatal("CloneWithRedirectPolicy mutated base CheckRedirect")
	}
}

func TestRedirectPolicies(t *testing.T) {
	httpsReq := &http.Request{URL: &url.URL{Scheme: "https", Host: "example.com"}}
	httpReq := &http.Request{URL: &url.URL{Scheme: "http", Host: "example.com"}}
	ftpReq := &http.Request{URL: &url.URL{Scheme: "ftp", Host: "example.com"}}

	noDowngrade := NoDowngradeRedirectPolicy(2, "image")
	if err := noDowngrade(httpsReq, []*http.Request{httpsReq}); err != nil {
		t.Fatalf("HTTPS->HTTPS rejected: %v", err)
	}
	if err := noDowngrade(httpReq, []*http.Request{httpsReq}); err == nil {
		t.Fatal("HTTPS->HTTP downgrade accepted")
	}
	if err := noDowngrade(httpReq, []*http.Request{httpReq, httpsReq}); err == nil {
		t.Fatal("HTTP->HTTPS->HTTP downgrade accepted")
	}
	if err := noDowngrade(ftpReq, []*http.Request{httpReq}); err == nil {
		t.Fatal("FTP redirect accepted")
	}
	if err := noDowngrade(httpsReq, []*http.Request{httpsReq, httpsReq, httpsReq}); err == nil {
		t.Fatal("hop limit exceeded accepted")
	}

	httpsOnly := HTTPSRedirectPolicy(2, "archive")
	if err := httpsOnly(httpsReq, []*http.Request{httpsReq, httpsReq}); err != nil {
		t.Fatalf("within hop limit HTTPS rejected: %v", err)
	}
	if err := httpsOnly(httpReq, []*http.Request{httpsReq}); err == nil {
		t.Fatal("non-HTTPS redirect accepted")
	}
	if err := httpsOnly(httpsReq, []*http.Request{httpsReq, httpsReq, httpsReq}); err == nil {
		t.Fatal("hop limit exceeded accepted")
	}
}

func TestRetryHelpers(t *testing.T) {
	for _, code := range []int{408, 429, 500, 502, 503, 504} {
		if !RetryableStatus(code) {
			t.Fatalf("status %d should be retryable", code)
		}
	}
	for _, code := range []int{200, 400, 401, 403, 404, 416} {
		if RetryableStatus(code) {
			t.Fatalf("status %d should not be retryable", code)
		}
	}
	if got := RetryDelay(500*time.Millisecond, ""); got != 500*time.Millisecond {
		t.Fatalf("empty Retry-After = %v", got)
	}
	if got := RetryDelay(500*time.Millisecond, "5"); got != 5*time.Second {
		t.Fatalf("Retry-After 5 = %v", got)
	}
	if got := RetryDelay(500*time.Millisecond, "120"); got != 31*time.Second {
		t.Fatalf("Retry-After 120 = %v, want 31s cap", got)
	}
	future := time.Now().UTC().Add(4 * time.Second).Format(http.TimeFormat)
	if got := RetryDelay(500*time.Millisecond, future); got < 2*time.Second || got > 5*time.Second {
		t.Fatalf("Retry-After date = %v", got)
	}
	if err := WaitRetry(context.Background(), time.Millisecond); err != nil {
		t.Fatalf("WaitRetry elapsed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := WaitRetry(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitRetry canceled = %v", err)
	}
}
