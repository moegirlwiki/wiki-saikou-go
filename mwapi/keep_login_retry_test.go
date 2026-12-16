package mwapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPostWithTokenKeepsAutomaticReloginAfterBadToken(t *testing.T) {
	for _, tc := range []struct {
		name, assertion        string
		wantWrites, wantLogins int32
	}{
		{"automatic assertion", "", 3, 2},
		{"explicit assertion", "Other", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes, logins atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.FormValue("action") {
				case "login":
					logins.Add(1)
					fmt.Fprint(w, `{"login":{"result":"Success","lgusername":"Alice"}}`)
				case "query":
					fmt.Fprint(w, `{"query":{"tokens":{"logintoken":"login","csrftoken":"fixture"}}}`)
				case "edit":
					want := tc.assertion
					if want == "" {
						want = "Alice"
					}
					if got := r.FormValue("assertuser"); got != want {
						t.Errorf("assertuser=%q, want %q", got, want)
					}
					switch writes.Add(1) {
					case 1:
						fmt.Fprint(w, `{"error":{"code":"badtoken"}}`)
					case 2:
						fmt.Fprint(w, `{"error":{"code":"assertuserfailed"}}`)
					default:
						fmt.Fprint(w, `{"edit":{"result":"Success"}}`)
					}
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			c := New(server.URL + "/api.php")
			if _, err := c.Login(ctx, "Alice", "fixture"); err != nil {
				t.Fatal(err)
			}
			opts := map[string]any{"action": "edit"}
			if tc.assertion != "" {
				opts["assertuser"] = tc.assertion
			}
			_, err := c.PostWithToken(ctx, TokenCSRF, opts, nil)
			if tc.assertion == "" && err != nil {
				t.Fatal(err)
			}
			if tc.assertion != "" {
				if apiErr, ok := IsMediaWikiApiError(err); !ok || apiErr.Code != "assertuserfailed" {
					t.Fatalf("explicit assertion must not trigger relogin: %v", err)
				}
			}
			if writes.Load() != tc.wantWrites || logins.Load() != tc.wantLogins {
				t.Fatalf("writes=%d logins=%d; want %d and %d", writes.Load(), logins.Load(), tc.wantWrites, tc.wantLogins)
			}
		})
	}
}

type waitingTokenContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (ctx *waitingTokenContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func TestGetTokenCancellationIsLocal(t *testing.T) {
	for _, cancelLeader := range []bool{false, true} {
		name := "waiter cancels"
		if cancelLeader {
			name = "leader cancels"
		}
		t.Run(name, func(t *testing.T) {
			ctx, timeout := context.WithTimeout(context.Background(), 3*time.Second)
			defer timeout()
			started, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				fmt.Fprint(w, `{"query":{"tokens":{"csrftoken":"fixture"}}}`)
			}))
			defer server.Close()
			c := New(server.URL + "/api.php")
			leader, cancelFirst := context.WithCancelCause(ctx)
			defer cancelFirst(nil)
			second, cancelSecond := context.WithCancel(ctx)
			defer cancelSecond()
			waiter := &waitingTokenContext{Context: second, waiting: make(chan struct{})}
			fetch := func(ctx context.Context) <-chan error {
				done := make(chan error, 1)
				go func() {
					tok, err := c.GetToken(ctx, TokenCSRF)
					if err == nil && tok != "fixture" {
						err = fmt.Errorf("token=%q", tok)
					}
					done <- err
				}()
				return done
			}
			a := fetch(leader)
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("first request never started")
			}
			b := fetch(waiter)
			select {
			case <-waiter.waiting:
			case <-ctx.Done():
				t.Fatal("second caller did not wait")
			}

			canceled, survived := b, a
			wantCalls := int32(1)
			if cancelLeader {
				canceled, survived = a, b
				wantCalls = 2
				cancelFirst(errors.New("caller no longer needs the token"))
			} else {
				cancelSecond()
			}
			select {
			case err := <-canceled:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled caller: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("canceled caller did not return")
			}
			if !cancelLeader {
				close(release)
			}
			select {
			case err := <-survived:
				if err != nil {
					t.Fatalf("live caller: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("live caller did not return")
			}
			if calls.Load() != wantCalls {
				t.Fatalf("token requests=%d, want %d", calls.Load(), wantCalls)
			}
		})
	}
}
