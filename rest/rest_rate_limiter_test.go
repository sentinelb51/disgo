package rest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func newRateLimitResponse(status int, headers map[string]string) *http.Response {
	rs := &http.Response{StatusCode: status, Header: http.Header{}}
	for k, v := range headers {
		rs.Header.Set(k, v)
	}
	return rs
}

func TestRateLimiterFractionalResetAfter(t *testing.T) {
	l := NewRateLimiter(WithCleanupInterval(time.Hour))
	endpoint := GetGatewayBot.Compile(nil)

	if err := l.Wait(context.Background(), endpoint); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := l.Unlock(endpoint, newRateLimitResponse(http.StatusOK, map[string]string{
		"X-RateLimit-Bucket":      "abcd1234",
		"X-RateLimit-Limit":       "5",
		"X-RateLimit-Remaining":   "0",
		"X-RateLimit-Reset-After": "0.75",
	})); err != nil {
		t.Fatal(err)
	}

	if err := l.Wait(context.Background(), endpoint); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited < 700*time.Millisecond {
		t.Errorf("next request on an exhausted bucket went out after %s, want at least the 0.75s of X-RateLimit-Reset-After", waited)
	}
	_ = l.Unlock(endpoint, nil)
}

func TestClientWaitsOnRateLimitWithoutBucket(t *testing.T) {
	tests := []struct {
		name    string
		headers map[string]string
	}{
		{
			// Discord's documented global rate limit response carries no X-RateLimit-Bucket.
			name: "global",
			headers: map[string]string{
				"Retry-After":        "1",
				"X-RateLimit-Global": "true",
				"X-RateLimit-Scope":  "global",
				"Via":                "1.1 google",
			},
		},
		{
			// Cloudflare's 429s carry none of Discord's headers.
			name: "cloudflare",
			headers: map[string]string{
				"Retry-After": "1",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				mu    sync.Mutex
				times []time.Time
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				times = append(times, time.Now())
				first := len(times) == 1
				mu.Unlock()
				if first {
					for k, v := range tt.headers {
						w.Header().Set(k, v)
					}
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"message": "You are being rate limited.", "retry_after": 0.9, "global": true}`))
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()

			client := NewClient("token", WithURL(srv.URL), WithHTTPClient(srv.Client()), WithRateLimiterConfigOpts(WithCleanupInterval(time.Hour)))
			if err := client.Do(GetGatewayBot.Compile(nil), nil, nil); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(times) != 2 {
				t.Fatalf("got %d requests, want 2", len(times))
			}
			if waited := times[1].Sub(times[0]); waited < 900*time.Millisecond {
				t.Errorf("retried after %s, want at least the 1s of Retry-After", waited)
			}
		})
	}
}

// Run with -race: Unlock records a global rate limit while requests on other buckets read it in Wait.
func TestRateLimiterGlobalConcurrentAccess(t *testing.T) {
	l := NewRateLimiter(WithCleanupInterval(time.Hour))
	global := GetGatewayBot.Compile(nil)
	other := GetCurrentUser.Compile(nil)

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			if err := l.Wait(context.Background(), global); err != nil {
				t.Error(err)
				return
			}
			_ = l.Unlock(global, newRateLimitResponse(http.StatusTooManyRequests, map[string]string{
				"Retry-After":        "0",
				"X-RateLimit-Global": "true",
			}))
		}
	})
	wg.Go(func() {
		for range 100 {
			if err := l.Wait(context.Background(), other); err != nil {
				t.Error(err)
				return
			}
			_ = l.Unlock(other, nil)
		}
	})
	wg.Wait()
}

func TestRateLimiterExhaustedBucketWaitsForGlobal(t *testing.T) {
	l := NewRateLimiter(WithCleanupInterval(time.Hour))
	exhausted := GetGatewayBot.Compile(nil)
	global := GetCurrentUser.Compile(nil)

	if err := l.Wait(context.Background(), exhausted); err != nil {
		t.Fatal(err)
	}
	if err := l.Unlock(exhausted, newRateLimitResponse(http.StatusOK, map[string]string{
		"X-RateLimit-Bucket":      "abcd1234",
		"X-RateLimit-Limit":       "5",
		"X-RateLimit-Remaining":   "0",
		"X-RateLimit-Reset-After": "0.2",
	})); err != nil {
		t.Fatal(err)
	}

	if err := l.Wait(context.Background(), global); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := l.Unlock(global, newRateLimitResponse(http.StatusTooManyRequests, map[string]string{
		"Retry-After":        "1",
		"X-RateLimit-Global": "true",
	})); err != nil {
		t.Fatal(err)
	}

	if err := l.Wait(context.Background(), exhausted); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited < 900*time.Millisecond {
		t.Errorf("request went out %s into a 1s global rate limit", waited)
	}
	_ = l.Unlock(exhausted, nil)
}

// Run with -race: one request updates its bucket in Unlock while the next one waits for that bucket.
func TestRateLimiterBucketConcurrentAccess(t *testing.T) {
	l := NewRateLimiter(WithCleanupInterval(time.Hour))
	endpoint := GetGatewayBot.Compile(nil)

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			for range 100 {
				if err := l.Wait(context.Background(), endpoint); err != nil {
					t.Error(err)
					return
				}
				_ = l.Unlock(endpoint, newRateLimitResponse(http.StatusOK, map[string]string{
					"X-RateLimit-Bucket":      "abcd1234",
					"X-RateLimit-Limit":       "5",
					"X-RateLimit-Remaining":   "4",
					"X-RateLimit-Reset-After": "1",
				}))
			}
		})
	}
	wg.Wait()
}

func TestClientCloseWaitsForPendingRequest(t *testing.T) {
	received := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(received)
		<-release
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := NewClient("token", WithURL(srv.URL), WithHTTPClient(srv.Client()), WithRateLimiterConfigOpts(WithCleanupInterval(time.Hour)))
	done := make(chan error, 1)
	go func() {
		done <- client.Do(GetGatewayBot.Compile(nil), nil, nil)
	}()
	<-received

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	closed := make(chan struct{})
	go func() {
		client.Close(ctx)
		close(closed)
	}()
	time.Sleep(100 * time.Millisecond)
	close(release)

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("pending request did not finish while Close waited for it")
	}
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("Close did not return once the pending request finished")
	}
}

func countCleanupGoroutines() int {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	return strings.Count(string(buf[:n]), "(*rateLimiterImpl).cleanup(")
}

func TestRateLimiterCloseStopsCleanup(t *testing.T) {
	before := countCleanupGoroutines()
	l := NewRateLimiter(WithCleanupInterval(time.Hour))
	l.Close(context.Background())

	deadline := time.Now().Add(time.Second)
	for countCleanupGoroutines() > before {
		if time.Now().After(deadline) {
			t.Fatal("cleanup goroutine still running after Close")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The cleanup removes unlocked buckets whose reset has passed, which may race with a Wait that has fetched
// the bucket but not locked it yet. Unlock must still release the bucket Wait locked.
func TestRateLimiterCleanupDuringWait(t *testing.T) {
	l := NewRateLimiter(WithCleanupInterval(time.Hour)).(*rateLimiterImpl)
	defer l.Close(context.Background())
	endpoint := GetGatewayBot.Compile(nil)

	ctx, cancel := context.WithCancel(context.Background())
	var cleanups sync.WaitGroup
	cleanups.Go(func() {
		for ctx.Err() == nil {
			l.doCleanup()
		}
	})

	var requests sync.WaitGroup
	for range 4 {
		requests.Go(func() {
			for range 5000 {
				if err := l.Wait(context.Background(), endpoint); err != nil {
					t.Error(err)
					return
				}
				_ = l.Unlock(endpoint, nil)
			}
		})
	}
	done := make(chan struct{})
	go func() {
		requests.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Error("requests stuck on a bucket the cleanup removed")
	}
	cancel()
	cleanups.Wait()
}

func TestRateLimiterAfterClose(t *testing.T) {
	l := NewRateLimiter(WithCleanupInterval(time.Hour))
	endpoint := GetGatewayBot.Compile(nil)
	if err := l.Wait(context.Background(), endpoint); err != nil {
		t.Fatal(err)
	}
	_ = l.Unlock(endpoint, nil)

	l.Close(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	l.Close(ctx)
	if ctx.Err() != nil {
		t.Error("second Close blocked on the buckets the first one locked")
	}

	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := l.Wait(ctx, endpoint); !errors.Is(err, ErrRateLimiterClosed) {
		t.Fatalf("request after Close: %v, want ErrRateLimiterClosed", err)
	}
}

func testRateLimiterConfig() rateLimiterConfig {
	cfg := defaultRateLimiterConfig()
	cfg.apply(nil)
	return cfg
}

func TestRateLimiterUnlockRetryAfter(t *testing.T) {
	for _, test := range []struct {
		name       string
		bucket     bool
		global     bool
		cloudflare bool
	}{
		{name: "route integer", bucket: true},
		{name: "global integer", bucket: true, global: true},
		{name: "cloudflare integer", bucket: true, cloudflare: true},
		{name: "global without bucket", global: true},
		{name: "cloudflare without bucket", cloudflare: true},
		{name: "route without bucket"},
	} {
		t.Run(test.name, func(t *testing.T) {
			limiter := &rateLimiterImpl{config: testRateLimiterConfig(), buckets: map[string]*bucket{}}
			endpoint := GetChannel.Compile(nil, 123)
			if err := limiter.Wait(context.Background(), endpoint); err != nil {
				t.Fatal(err)
			}
			header := http.Header{}
			header.Set("Retry-After", "2")
			if test.bucket {
				header.Set("X-RateLimit-Bucket", "test-bucket")
			}
			if test.global {
				header.Set("X-RateLimit-Global", "true")
			}
			if !test.cloudflare {
				header.Set("Via", "1.1 google")
			}
			before := time.Now()
			if err := limiter.Unlock(endpoint, &http.Response{StatusCode: http.StatusTooManyRequests, Header: header}); err != nil {
				t.Fatal(err)
			}
			after := time.Now()
			delay := 2 * time.Second
			reset := limiter.getBucket(limiter.getRouteHash(endpoint), false).Reset
			waitEndpoint := endpoint
			if test.global || test.cloudflare {
				reset = limiter.global
				waitEndpoint = GetChannel.Compile(nil, 456)
			}
			if reset.Before(before.Add(delay)) || reset.After(after.Add(delay)) {
				t.Fatalf("reset = %v, want between %v and %v", reset, before.Add(delay), after.Add(delay))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			defer cancel()
			if err := limiter.Wait(ctx, waitEndpoint); !errors.Is(err, context.DeadlineExceeded) {
				if err == nil {
					_ = limiter.Unlock(waitEndpoint, nil)
				}
				t.Fatalf("Wait = %v, want context.DeadlineExceeded", err)
			}
		})
	}
}

func TestRateLimiterUnlockResetAfter(t *testing.T) {
	for _, test := range []struct {
		value string
		delay time.Duration
	}{
		{value: "0.25", delay: 250 * time.Millisecond},
		{value: "1.25", delay: 1250 * time.Millisecond},
		{value: "2", delay: 2 * time.Second},
	} {
		t.Run(test.value, func(t *testing.T) {
			limiter := &rateLimiterImpl{config: testRateLimiterConfig(), buckets: map[string]*bucket{}}
			endpoint := GetChannel.Compile(nil, 123)
			if err := limiter.Wait(context.Background(), endpoint); err != nil {
				t.Fatal(err)
			}
			header := http.Header{}
			header.Set("X-RateLimit-Bucket", "test-bucket")
			header.Set("X-RateLimit-Limit", "5")
			header.Set("X-RateLimit-Remaining", "0")
			header.Set("X-RateLimit-Reset-After", test.value)
			before := time.Now()
			if err := limiter.Unlock(endpoint, &http.Response{StatusCode: http.StatusOK, Header: header}); err != nil {
				t.Fatal(err)
			}
			after := time.Now()
			reset := limiter.getBucket(limiter.getRouteHash(endpoint), false).Reset
			if reset.Before(before.Add(test.delay)) || reset.After(after.Add(test.delay)) {
				t.Fatalf("reset = %v, want between %v and %v", reset, before.Add(test.delay), after.Add(test.delay))
			}
		})
	}
}
