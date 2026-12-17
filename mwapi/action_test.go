package mwapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestActionRetryHTTPAndMaxlag(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "0")
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(503)
			fmt.Fprint(w, "<html>busy</html>")
		case 2:
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"code":"ratelimited"}}`)
		case 3:
			fmt.Fprint(w, `{"error":{"code":"maxlag","text":"lagged"}}`)
		default:
			fmt.Fprint(w, `{"continue":{"continue":"-||","cmcontinue":"abc"},"query":{}}`)
		}
	}))
	defer srv.Close()
	var seen []int
	policy := RetryPolicy{Attempts: 4, Delay: CreateRetryDelay(BackoffOptions{}), OnRetry: func(_ error, i int) { seen = append(seen, i) }, ShouldRetry: func(err error, _ int) bool {
		e, ok := IsMediaWikiApiError(err)
		return IsRetryableTransportError(err) || ok && e.Code == "maxlag"
	}}
	c := New(srv.URL+"/api.php", WithThrowOnApiError(true))
	response, err := c.GetWithOptions(context.Background(), nil, &RequestOptions{Retry: &policy})
	if err != nil || response.Continue["cmcontinue"] != "abc" || fmt.Sprint(seen) != "[0 1 2]" {
		t.Fatalf("response=%+v err=%v retries=%v", response, err, seen)
	}
}

func TestWriteDoesNotRetryByDefault(t *testing.T) {
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("meta") == "tokens" {
			fmt.Fprint(w, `{"query":{"tokens":{"csrftoken":"fresh"}}}`)
			return
		}
		writes.Add(1)
		w.WriteHeader(503)
		fmt.Fprint(w, "busy")
	}))
	defer srv.Close()
	c := New(srv.URL+"/api.php", WithRetryPolicy(RetryPolicy{Attempts: 3, ShouldRetry: func(error, int) bool { return true }}))
	_, err := c.PostWithToken(context.Background(), TokenCSRF, map[string]any{"action": "edit"}, nil)
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != 503 || writes.Load() != 1 {
		t.Fatalf("err=%v writes=%d", err, writes.Load())
	}
}

func TestRetriesCancelDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := RetryPolicy{Attempts: 3, ShouldRetry: func(error, int) bool { return true }, OnRetry: func(error, int) { cancel() }, Delay: func(error, int) time.Duration { return time.Minute }}
	count := 0
	_, err := executeRetry(ctx, p, func() (*Response, error) { count++; return nil, io.ErrUnexpectedEOF })
	if !errors.Is(err, context.Canceled) || count != 1 {
		t.Fatalf("err=%v count=%d", err, count)
	}
}

func TestRetryAfterDateAndFallback(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	h := http.Header{"Retry-After": {now.Add(3 * time.Second).UTC().Format(http.TimeFormat)}}
	e := &HTTPError{Header: h}
	if got, ok := ParseRetryAfter(e, now, 2*time.Second); !ok || got != 2*time.Second {
		t.Fatalf("delay=%v parsed=%v", got, ok)
	}
	h.Set("Retry-After", "invalid")
	if got := CreateRetryDelay(BackoffOptions{})(e, 2); got != 400*time.Millisecond {
		t.Fatalf("delay=%v", got)
	}
}

func TestMultipartSurvivesBadToken(t *testing.T) {
	var token, uploads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			fmt.Fprintf(w, `{"query":{"tokens":{"csrftoken":"token-%d"}}}`, token.Add(1))
			return
		}
		if err := r.ParseMultipartForm(1024); err != nil {
			t.Error(err)
			return
		}
		f, h, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		body, _ := io.ReadAll(f)
		if string(body) != "file contents" || h.Header.Get("Content-Type") != "text/plain" {
			t.Errorf("body=%q headers=%v", body, h.Header)
		}
		if uploads.Add(1) == 1 {
			fmt.Fprint(w, `{"error":{"code":"badtoken"}}`)
			return
		}
		fmt.Fprint(w, `{"upload":{"result":"Success"}}`)
	}))
	defer srv.Close()
	c := New(srv.URL + "/api.php")
	_, err := c.PostWithToken(context.Background(), TokenCSRF, map[string]any{"action": "upload", "file": File{Filename: "file.txt", ContentType: "text/plain", Reader: strings.NewReader("file contents")}}, nil)
	if err != nil || uploads.Load() != 2 {
		t.Fatalf("err=%v uploads=%d", err, uploads.Load())
	}
}

func TestActionPreservesHTTPAndAPIErrorTypes(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error":{"code":"maxlag","info":"busy"}}`)
	}))
	defer s.Close()
	c := New(s.URL, WithThrowOnApiError(true))
	_, err := c.Get(context.Background(), nil)
	var httpErr *HTTPError
	var apiErr *MediaWikiApiError
	if !errors.As(err, &httpErr) || !errors.As(err, &apiErr) || apiErr.Code != "maxlag" {
		t.Fatalf("both error types should be inspectable: %v", err)
	}
}

func TestBackoffCapsJitter(t *testing.T) {
	delay := CreateRetryDelay(BackoffOptions{BaseDelay: time.Second, MaxDelay: 2 * time.Second, Jitter: 1})
	if got := delay(nil, 10); got != 2*time.Second {
		t.Fatalf("jittered capped delay = %s", got)
	}
}
func TestFetchTokensWarmsCache(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 && r.URL.Query().Get("type") != "csrf|patrol" {
			t.Errorf("batch types = %q", r.URL.Query().Get("type"))
		}
		fmt.Fprint(w, `{"query":{"tokens":{"csrftoken":"cached","patroltoken":"patrol"}}}`)
	}))
	defer server.Close()
	c := New(server.URL + "/api.php")
	ctx := context.Background()
	if _, err := c.FetchTokens(ctx, TokenCSRF, TokenType("patrol")); err != nil {
		t.Fatal(err)
	}
	if token, err := c.GetToken(ctx, TokenCSRF); err != nil || token != "cached" || requests.Load() != 1 {
		t.Fatalf("token=%q requests=%d err=%v", token, requests.Load(), err)
	}
	if token, err := c.GetFreshToken(ctx, TokenCSRF); err != nil || token != "cached" || requests.Load() != 2 {
		t.Fatalf("refresh token=%q requests=%d err=%v", token, requests.Load(), err)
	}
}

func TestRetryBudgetIncludesSessionRecovery(t *testing.T) {
	var logins, queries atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		switch {
		case r.Form.Get("meta") == "tokens":
			fmt.Fprint(w, `{"query":{"tokens":{"logintoken":"token"}}}`)
		case r.Form.Get("action") == "login":
			logins.Add(1)
			fmt.Fprint(w, `{"login":{"result":"Success","lgusername":"Alice"}}`)
		default:
			switch queries.Add(1) {
			case 2:
				fmt.Fprint(w, `{"errors":[{"code":"assertnameduserfailed"}]}`)
			default:
				w.WriteHeader(503)
				fmt.Fprint(w, `{}`)
			}
		}
	}))
	defer srv.Close()
	c := New(srv.URL+"/api.php", WithThrowOnApiError(true))
	ctx := context.Background()
	if _, err := c.Login(ctx, "Alice@bot", "test"); err != nil {
		t.Fatal(err)
	}
	p := RetryPolicy{Attempts: 2, ShouldRetry: func(err error, _ int) bool { return IsRetryableTransportError(err) }}
	if _, err := c.GetWithOptions(ctx, nil, &RequestOptions{Retry: &p}); err == nil || queries.Load() != 3 || logins.Load() != 2 {
		t.Fatalf("queries=%d logins=%d err=%v", queries.Load(), logins.Load(), err)
	}
}

func TestForcedTokenRefreshAfterSessionRecovery(t *testing.T) {
	var logins atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		switch {
		case r.Form.Get("action") == "login":
			logins.Add(1)
			fmt.Fprint(w, `{"login":{"result":"Success","lgusername":"Alice"}}`)
		case r.Form.Get("type") == "login":
			fmt.Fprint(w, `{"query":{"tokens":{"logintoken":"login"}}}`)
		case logins.Load() == 1:
			fmt.Fprint(w, `{"errors":[{"code":"assertnameduserfailed"}]}`)
		default:
			fmt.Fprint(w, `{"query":{"tokens":{"csrftoken":"fresh"}}}`)
		}
	}))
	defer srv.Close()
	c := New(srv.URL + "/api.php")
	ctx := context.Background()
	if _, err := c.Login(ctx, "Alice@bot", "fixture"); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetFreshToken(ctx, TokenCSRF)
	if err != nil || got != "fresh" || logins.Load() != 2 {
		t.Fatalf("token=%q err=%v logins=%d", got, err, logins.Load())
	}
}

func TestExplicitPostRetryReplaysStream(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil || string(data) != "payload" {
			t.Errorf("file=%q err=%v", data, err)
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		fmt.Fprint(w, "{}")
	}))
	defer srv.Close()
	p := RetryPolicy{Attempts: 2, ShouldRetry: func(err error, _ int) bool { return IsRetryableTransportError(err) }}
	c := New(srv.URL + "/api.php")
	_, err := c.PostWithOptions(context.Background(), map[string]any{"file": io.LimitReader(strings.NewReader("payload"), 7)}, &RequestOptions{Retry: &p})
	if err != nil || calls.Load() != 2 {
		t.Fatalf("calls=%d error=%v", calls.Load(), err)
	}
}
