package providerhttp

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// fastRetries keeps waits short so the tests stay fast.
var fastRetries = llm.HTTPRetries{
	InitialDelay: time.Millisecond,
	MaxDelay:     5 * time.Millisecond,
}

// retryServer counts requests and answers request n (from 1) with handle.
func retryServer(
	t *testing.T,
	handle func(n int32, w http.ResponseWriter, r *http.Request),
) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handle(count.Add(1), w, r)
	}))
	t.Cleanup(server.Close)
	return server, &count
}

// dropConnection closes the connection under w without a complete response.
func dropConnection(t *testing.T, w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	conn.Close()
}

// lineSend is a minimal model client send: one text delta per body line.
func lineSend(client Client) func(context.Context, llm.Call) (llm.Result, error) {
	return func(ctx context.Context, call llm.Call) (llm.Result, error) {
		resp, err := client.Post(ctx, call.Request)
		if err != nil {
			return llm.Result{}, err
		}
		defer resp.Body.Close()
		var result llm.Result
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			result.ID += scanner.Text()
			Emit(call.Sink, llm.Delta{Kind: llm.DeltaText, Text: scanner.Text()})
		}
		if err := scanner.Err(); err != nil {
			return result, StreamFailure(client.Provider, err)
		}
		return result, Complete(client.Provider, resp.Body)
	}
}

func retryClient(
	t *testing.T,
	endpoint string,
	timeouts llm.HTTPTimeouts,
	retries llm.HTTPRetries,
	tools ...tool.Definition,
) (Client, llm.Request) {
	t.Helper()
	client, err := NewClient(
		"test", "test.chat", endpoint, "", nil, nil, nil,
		llm.CapabilityAdjust, timeouts, retries,
	)
	if err != nil {
		t.Fatal(err)
	}
	input := llm.Input{
		Model: "m", Stream: true, Tools: tools,
		Messages: []llm.Message{llm.UserMessage(llm.Text("hi"))},
	}
	prepared, err := client.Prepare(input, input, map[string]any{"model": "m"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return client, prepared
}

func sendWithRetries(
	t *testing.T,
	ctx context.Context,
	endpoint string,
	timeouts llm.HTTPTimeouts,
	retries llm.HTTPRetries,
	sink llm.Sink,
	tools ...tool.Definition,
) (llm.Result, error) {
	t.Helper()
	client, prepared := retryClient(t, endpoint, timeouts, retries, tools...)
	return client.Retry(ctx, llm.Call{Request: prepared, Sink: sink}, lineSend(client))
}

func requireStatus(t *testing.T, err error, status int) {
	t.Helper()
	failure, ok := errors.AsType[*llm.Error](err)
	if !ok || failure.Status != status {
		t.Fatalf("err=%v, want status %d", err, status)
	}
}

func TestRetryResendsAfterResetBeforeHeaders(t *testing.T) {
	server, count := retryServer(t, func(n int32, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			dropConnection(t, w)
			return
		}
		io.WriteString(w, "ok")
	})
	result, err := sendWithRetries(t, t.Context(), server.URL, llm.HTTPTimeouts{}, fastRetries, nil)
	if err != nil || result.ID != "ok" || count.Load() != 2 {
		t.Fatalf("result=%q err=%v requests=%d", result.ID, err, count.Load())
	}
}

// timeoutOnce fails its first round trip with a dial timeout, which matches
// context.DeadlineExceeded as net's timeout errors do.
type timeoutOnce struct{ failed atomic.Bool }

func (o *timeoutOnce) RoundTrip(r *http.Request) (*http.Response, error) {
	if !o.failed.Swap(true) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestRetryResendsAfterDialTimeout(t *testing.T) {
	server, count := retryServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "ok")
	})
	client, prepared := retryClient(t, server.URL, llm.HTTPTimeouts{}, fastRetries)
	client.HTTP = &http.Client{Transport: &timeoutOnce{}}
	result, err := client.Retry(t.Context(), llm.Call{Request: prepared}, lineSend(client))
	if err != nil || result.ID != "ok" || count.Load() != 1 {
		t.Fatalf("result=%q err=%v requests=%d", result.ID, err, count.Load())
	}
}

func TestRetryResendsAfterOverloaded(t *testing.T) {
	server, count := retryServer(t, func(n int32, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			w.WriteHeader(529)
			io.WriteString(w, `{"error":{"type":"overloaded_error"}}`)
			return
		}
		io.WriteString(w, "ok")
	})
	result, err := sendWithRetries(t, t.Context(), server.URL, llm.HTTPTimeouts{}, fastRetries, nil)
	if err != nil || result.ID != "ok" || count.Load() != 2 {
		t.Fatalf("result=%q err=%v requests=%d", result.ID, err, count.Load())
	}
}

func TestRetryHonorsRetryAfterUpToMaxDelay(t *testing.T) {
	limited := func(after string) http.HandlerFunc {
		var count atomic.Int32
		return func(w http.ResponseWriter, _ *http.Request) {
			if count.Add(1) == 1 {
				w.Header().Set("Retry-After", after)
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			io.WriteString(w, "ok")
		}
	}
	retries := llm.HTTPRetries{InitialDelay: time.Millisecond, MaxDelay: time.Second}
	server := httptest.NewServer(limited("0.15"))
	defer server.Close()
	start := time.Now()
	_, err := sendWithRetries(t, t.Context(), server.URL, llm.HTTPTimeouts{}, retries, nil)
	if elapsed := time.Since(start); err != nil || elapsed < 150*time.Millisecond {
		t.Fatalf("err=%v elapsed=%v, want Retry-After honored", err, elapsed)
	}
	// A Retry-After past MaxDelay waits only MaxDelay.
	capped := httptest.NewServer(limited("30"))
	defer capped.Close()
	retries.MaxDelay = 20 * time.Millisecond
	start = time.Now()
	_, err = sendWithRetries(t, t.Context(), capped.URL, llm.HTTPTimeouts{}, retries, nil)
	if elapsed := time.Since(start); err != nil || elapsed > 2*time.Second {
		t.Fatalf("err=%v elapsed=%v, want wait capped at MaxDelay", err, elapsed)
	}
}

func TestRetryStopsAfterFirstDelta(t *testing.T) {
	server, count := retryServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "partial\n")
		w.(http.Flusher).Flush()
		dropConnection(t, w)
	})
	var deltas int
	result, err := sendWithRetries(t, t.Context(), server.URL, llm.HTTPTimeouts{}, fastRetries,
		func(llm.Delta) { deltas++ })
	failure, ok := errors.AsType[*llm.Error](err)
	if !ok || failure.Category != llm.ErrorTransport || count.Load() != 1 ||
		deltas != 1 || result.ID != "partial" {
		t.Fatalf("err=%v requests=%d deltas=%d result=%q", err, count.Load(), deltas, result.ID)
	}
}

func TestRetryStopsAfterDeltaWithoutSink(t *testing.T) {
	server, count := retryServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "partial\n")
		w.(http.Flusher).Flush()
		dropConnection(t, w)
	})
	_, err := sendWithRetries(t, t.Context(), server.URL, llm.HTTPTimeouts{}, fastRetries, nil)
	if err == nil || count.Load() != 1 {
		t.Fatalf("err=%v requests=%d", err, count.Load())
	}
}

func TestRetryNeverResendsBadRequest(t *testing.T) {
	server, count := retryServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"bad"}}`)
	})
	_, err := sendWithRetries(t, t.Context(), server.URL, llm.HTTPTimeouts{}, fastRetries, nil)
	requireStatus(t, err, http.StatusBadRequest)
	if count.Load() != 1 {
		t.Fatalf("requests=%d, want 1", count.Load())
	}
}

func TestRetryNeverResendsSpentQuota(t *testing.T) {
	server, count := retryServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"code":"insufficient_quota"}}`)
	})
	_, err := sendWithRetries(t, t.Context(), server.URL, llm.HTTPTimeouts{}, fastRetries, nil)
	requireStatus(t, err, http.StatusTooManyRequests)
	if count.Load() != 1 {
		t.Fatalf("requests=%d, want 1", count.Load())
	}
}

func TestRetryGivesUpAfterMax(t *testing.T) {
	server, count := retryServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	_, err := sendWithRetries(t, t.Context(), server.URL, llm.HTTPTimeouts{}, fastRetries, nil)
	requireStatus(t, err, http.StatusServiceUnavailable)
	if count.Load() != llm.DefaultHTTPRetriesMax+1 {
		t.Fatalf("requests=%d, want %d", count.Load(), llm.DefaultHTTPRetriesMax+1)
	}
}

func TestRetryCancelDuringWaitStopsPromptly(t *testing.T) {
	server, count := retryServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	slow := llm.HTTPRetries{InitialDelay: 10 * time.Second, MaxDelay: 10 * time.Second}
	start := time.Now()
	_, err := sendWithRetries(t, ctx, server.URL, llm.HTTPTimeouts{}, slow, nil)
	requireStatus(t, err, http.StatusServiceUnavailable)
	if elapsed := time.Since(start); elapsed > 2*time.Second || count.Load() != 1 {
		t.Fatalf("elapsed=%v requests=%d", elapsed, count.Load())
	}
}

func TestRetryWaitPastDeadlineReturnsAtOnce(t *testing.T) {
	server, count := retryServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	slow := llm.HTTPRetries{InitialDelay: 10 * time.Second, MaxDelay: 10 * time.Second}
	start := time.Now()
	_, err := sendWithRetries(t, ctx, server.URL, llm.HTTPTimeouts{}, slow, nil)
	requireStatus(t, err, http.StatusServiceUnavailable)
	if elapsed := time.Since(start); elapsed > time.Second || count.Load() != 1 {
		t.Fatalf("elapsed=%v requests=%d", elapsed, count.Load())
	}
}

func TestRetryDisabledSendsOnce(t *testing.T) {
	server, count := retryServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	off := fastRetries
	off.Max = -1
	_, err := sendWithRetries(t, t.Context(), server.URL, llm.HTTPTimeouts{}, off, nil)
	requireStatus(t, err, http.StatusServiceUnavailable)
	if count.Load() != 1 {
		t.Fatalf("requests=%d, want 1", count.Load())
	}
}

func TestDisableRateLimitRetriesKeepsOtherRetries(t *testing.T) {
	retries := fastRetries
	retries.DisableRateLimitRetries = true
	limited, count := retryServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := sendWithRetries(t, t.Context(), limited.URL, llm.HTTPTimeouts{}, retries, nil)
	requireStatus(t, err, http.StatusTooManyRequests)
	if count.Load() != 1 {
		t.Fatalf("429 requests=%d, want 1", count.Load())
	}
	busy, count := retryServer(t, func(n int32, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok")
	})
	_, err = sendWithRetries(t, t.Context(), busy.URL, llm.HTTPTimeouts{}, retries, nil)
	if err != nil || count.Load() != 2 {
		t.Fatalf("503 err=%v requests=%d, want 2", err, count.Load())
	}
}

func TestTotalBoundsWholeSendAcrossRetries(t *testing.T) {
	// Each request alone fits the Total; the tries together do not.
	server, count := retryServer(t, func(_ int32, w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(60 * time.Millisecond):
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	total := 100 * time.Millisecond
	retries := fastRetries
	retries.Max = 10
	_, err := sendWithRetries(t, t.Context(), server.URL, llm.HTTPTimeouts{Total: &total}, retries, nil)
	requireTimeoutReason(t, err, llm.ReasonCallTimeout)
	if n := count.Load(); n < 2 || n > 3 {
		t.Fatalf("requests=%d, want the Total to end the second try", n)
	}
}

func TestRetryResendsAfterResponseStartTimeout(t *testing.T) {
	server, count := retryServer(t, func(n int32, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			_, _ = io.ReadAll(r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
			return
		}
		io.WriteString(w, "ok")
	})
	timeouts := llm.HTTPTimeouts{ResponseStart: 50 * time.Millisecond}
	result, err := sendWithRetries(t, t.Context(), server.URL, timeouts, fastRetries, nil)
	if err != nil || result.ID != "ok" || count.Load() != 2 {
		t.Fatalf("result=%q err=%v requests=%d", result.ID, err, count.Load())
	}
}

func TestRetryNeverResendsStreamIdleTimeout(t *testing.T) {
	server, count := retryServer(t, func(_ int32, w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	})
	timeouts := llm.HTTPTimeouts{StreamIdle: 50 * time.Millisecond}
	_, err := sendWithRetries(t, t.Context(), server.URL, timeouts, fastRetries, nil)
	requireTimeoutReason(t, err, llm.ReasonStreamIdleTimeout)
	if count.Load() != 1 {
		t.Fatalf("requests=%d, want 1", count.Load())
	}
}

func TestRetryKeepsUnsafeProviderToolFromRunningTwice(t *testing.T) {
	connector := tool.Definition{
		Name: "connector",
		Kind: tool.KindProviderTool,
		ProviderTool: &tool.ProviderToolSpec{
			Provider: "test", API: "test.chat", Type: "mcp",
		},
	}
	reset, count := retryServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) {
		dropConnection(t, w)
	})
	_, err := sendWithRetries(t, t.Context(), reset.URL, llm.HTTPTimeouts{}, fastRetries, nil, connector)
	if err == nil || count.Load() != 1 {
		t.Fatalf("transport failure: err=%v requests=%d, want 1", err, count.Load())
	}
	// An explicit rejection says the provider ran nothing.
	busy, count := retryServer(t, func(n int32, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok")
	})
	_, err = sendWithRetries(t, t.Context(), busy.URL, llm.HTTPTimeouts{}, fastRetries, nil, connector)
	if err != nil || count.Load() != 2 {
		t.Fatalf("503: err=%v requests=%d, want 2", err, count.Load())
	}
	// A read-only provider tool is safe to run again.
	search := connector
	search.Annotations.ReadOnly = new(true)
	reset, count = retryServer(t, func(n int32, w http.ResponseWriter, _ *http.Request) {
		if n == 1 {
			dropConnection(t, w)
			return
		}
		io.WriteString(w, "ok")
	})
	_, err = sendWithRetries(t, t.Context(), reset.URL, llm.HTTPTimeouts{}, fastRetries, nil, search)
	if err != nil || count.Load() != 2 {
		t.Fatalf("read-only tool: err=%v requests=%d, want 2", err, count.Load())
	}
}

func TestRetryNeverResendsUnsentFailure(t *testing.T) {
	client, prepared := retryClient(t, "http://unused.invalid", llm.HTTPTimeouts{}, fastRetries)
	client.NoKey = NoAPIKey("test", "", true, "TEST_API_KEY")
	sends := 0
	send := func(ctx context.Context, call llm.Call) (llm.Result, error) {
		sends++
		return lineSend(client)(ctx, call)
	}
	_, err := client.Retry(t.Context(), llm.Call{Request: prepared}, send)
	if !errors.Is(err, llm.ErrNoAPIKey) || sends != 1 {
		t.Fatalf("err=%v sends=%d", err, sends)
	}
}

func TestRetryWaitGrowsAndHonorsRetryAfter(t *testing.T) {
	r := resolveRetries(llm.HTTPRetries{InitialDelay: 100 * time.Millisecond, MaxDelay: time.Second})
	for n, want := range []time.Duration{100, 200, 400, 800, 1000, 1000} {
		want *= time.Millisecond
		for range 20 {
			if got := retryWait(r, n, nil); got < want/2 || got > want {
				t.Fatalf("wait %d = %v, want within [%v, %v]", n, got, want/2, want)
			}
		}
	}
	if got := retryWait(r, 100, nil); got < 500*time.Millisecond || got > time.Second {
		t.Fatalf("large n wait = %v", got)
	}
	hinted := &llm.Error{RetryAfter: 700 * time.Millisecond}
	if got := retryWait(r, 0, hinted); got != 700*time.Millisecond {
		t.Fatalf("Retry-After wait = %v", got)
	}
	hinted.RetryAfter = time.Minute
	if got := retryWait(r, 0, hinted); got != time.Second {
		t.Fatalf("capped Retry-After wait = %v", got)
	}
}

func TestNegativeRetryDelaysRejected(t *testing.T) {
	for _, retries := range []llm.HTTPRetries{
		{InitialDelay: -time.Second},
		{MaxDelay: -time.Second},
	} {
		if _, err := NewClient(
			"test", "test.chat", "https://example.test", "", nil, nil, nil,
			llm.CapabilityAdjust, llm.HTTPTimeouts{}, retries,
		); err == nil {
			t.Fatalf("%+v accepted", retries)
		}
	}
}
