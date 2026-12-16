package mwapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
)

var _ func(*Client, context.Context, TokenType, map[string]any, *PostWithTokenOptions) (*Response, error) = (*Client).PostWithToken

func TestLogoutJarOwnership(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		callerOwned, serverError bool
	}{
		{"caller-owned success", true, false},
		{"caller-owned failure", true, true},
		{"SDK-owned failure", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var loginCount atomic.Int32
			wantAfterLogout := ""
			if tc.callerOwned && tc.serverError {
				wantAfterLogout = "session-1"
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.FormValue("action") {
				case "login":
					value := fmt.Sprintf("session-%d", loginCount.Add(1))
					http.SetCookie(w, &http.Cookie{Name: "sess", Value: value, Path: "/"})
					fmt.Fprint(w, `{"login":{"result":"Success","lgusername":"Alice"}}`)
				case "logout":
					if tc.serverError {
						fmt.Fprint(w, `{"error":{"code":"readonly"}}`)
						return
					}
					http.SetCookie(w, &http.Cookie{Name: "sess", Path: "/", MaxAge: -1})
					fmt.Fprint(w, `{"logout":""}`)
				case "query":
					fmt.Fprint(w, `{"query":{"tokens":{"logintoken":"l","csrftoken":"c"}}}`)
				default:
					value := ""
					if cookie, err := r.Cookie("sess"); err == nil {
						value = cookie.Value
					}
					if r.FormValue("assertuser") != "" || value != wantAfterLogout {
						t.Error("logout did not preserve the expected jar and clear the SDK assertion")
					}
					fmt.Fprint(w, `{}`)
				}
			}))
			defer srv.Close()

			hc := &http.Client{}
			if tc.callerOwned {
				hc.Jar, _ = cookiejar.New(nil)
			}
			c := New(srv.URL+"/api.php", WithHTTPClient(hc))
			ctx := context.Background()
			if _, err := c.Login(ctx, "Alice", "fixture"); err != nil {
				t.Fatal(err)
			}
			if tc.callerOwned {
				got := hc.Jar.Cookies(c.endpoint)
				if len(got) != 1 || got[0].Value != "session-1" || hc.CheckRedirect != nil {
					t.Fatal("login did not use the supplied jar or changed the supplied client's redirect policy")
				}
			}
			if err := c.Logout(ctx); tc.serverError {
				if api, ok := IsMediaWikiApiError(err); !ok || api.Code != "readonly" {
					t.Fatalf("logout error=%v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if c.Relogin(ctx) == nil || len(c.tokens) != 0 {
				t.Fatal("SDK credentials or tokens survived logout")
			}
			if tc.callerOwned && !tc.serverError && len(hc.Jar.Cookies(c.endpoint)) != 0 {
				t.Fatal("server cookie deletion was not applied to the caller's jar")
			}
			if _, err := c.Get(ctx, map[string]string{"action": "check"}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Login(ctx, "Alice", "fixture"); err != nil {
				t.Fatal(err)
			}
			if tc.callerOwned {
				got := hc.Jar.Cookies(c.endpoint)
				if len(got) != 1 || got[0].Value != "session-2" {
					t.Fatal("subsequent login did not use the caller's jar")
				}
			} else if hc.Jar != nil {
				t.Fatal("SDK mutated the caller's HTTP client")
			}
		})
	}
}

func TestCompletedWriteSurvivesRelogin(t *testing.T) {
	var edits atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.FormValue("action") {
		case "login":
			fmt.Fprint(w, `{"login":{"result":"Success","lgusername":"Alice"}}`)
		case "edit":
			if edits.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, `{"edit":{"result":"Success"}}`)
		default:
			fmt.Fprint(w, `{"query":{"tokens":{"logintoken":"l"}}}`)
		}
	}))
	defer srv.Close()
	defer cancel()
	c := New(srv.URL + "/api.php")
	if _, err := c.Login(ctx, "Alice", "fixture"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		r, err := c.Post(ctx, map[string]string{"action": "edit"})
		if err == nil && string(r.Raw) != `{"edit":{"result":"Success"}}` {
			err = errors.New("lost original edit response")
		}
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("edit did not start: %v", err)
	}
	err := c.Relogin(ctx)
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || edits.Load() != 1 {
		t.Fatalf("writes=%d error=%v", edits.Load(), err)
	}
}

func TestActionXMLPassThrough(t *testing.T) {
	const xml = `<api><query/></api>`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, xml) }))
	defer s.Close()
	r, err := New(s.URL+"/api.php", WithThrowOnApiError(true)).Get(context.Background(), url.Values{"format": {"xml"}})
	if err != nil || string(r.Raw) != xml {
		t.Fatalf("response=%v error=%v", r, err)
	}
}

func TestRedirectPolicy(t *testing.T) {
	calls := 0
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { calls++; return http.ErrUseLastResponse }}
	c := New("https://wiki.example/api.php", WithHTTPClient(hc))
	for _, target := range []string{"https://other.example/api.php", "http://wiki.example/api.php", "https://wiki.example/next"} {
		req, _ := http.NewRequest(http.MethodPost, target, nil)
		if err := c.hc.CheckRedirect(req, nil); !errors.Is(err, http.ErrUseLastResponse) {
			t.Fatalf("redirect %s: %v", target, err)
		}
	}
	if calls != 1 {
		t.Fatalf("expected only same-origin redirect to reach caller policy, got %d calls", calls)
	}
}
