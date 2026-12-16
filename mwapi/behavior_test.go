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

func TestCallerJarAndLogout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.FormValue("action") {
		case "login":
			http.SetCookie(w, &http.Cookie{Name: "sess", Value: "user", Path: "/"})
			fmt.Fprint(w, `{"login":{"result":"Success","lgusername":"Alice"}}`)
		case "logout":
			fmt.Fprint(w, `{"error":{"code":"readonly"}}`)
		case "query":
			fmt.Fprint(w, `{"query":{"tokens":{"logintoken":"l","csrftoken":"c"}}}`)
		default:
			if r.FormValue("assertuser") != "" || r.Header.Get("Cookie") != "" {
				t.Error("local session survived logout")
			}
			fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar}
	c := New(srv.URL+"/api.php", WithHTTPClient(hc))
	ctx := context.Background()
	if _, err := c.Login(ctx, "Alice", "fixture"); err != nil {
		t.Fatal(err)
	}
	if got := jar.Cookies(c.endpoint); len(got) != 1 || got[0].Value != "user" || hc.CheckRedirect != nil {
		t.Fatal("login did not reuse caller's cookie jar or changed caller's redirect policy")
	}
	if err, ok := IsMediaWikiApiError(c.Logout(ctx)); !ok || err.Code != "readonly" {
		t.Fatalf("logout error: %v", err)
	}
	if c.Relogin(ctx) == nil || len(c.tokens) != 0 {
		t.Fatal("credentials or tokens survived logout")
	}
	if _, err := c.Get(ctx, map[string]string{"action": "check"}); err != nil {
		t.Fatal(err)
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
