package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/moegirlwiki/wiki-saikou-go/mwapi"
)

func TestProfileCookieRotationAndDeletion(t *testing.T) {
	for _, env := range []string{"XDG_CONFIG_HOME", "HOME", "APPDATA"} {
		t.Setenv(env, t.TempDir())
	}
	checkCookies := func(r *http.Request, want ...string) {
		t.Helper()
		var got []string
		for _, c := range r.Cookies() {
			if c.Name == "session" {
				got = append(got, c.Value)
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s cookies=%v, want %v", r.URL, got, want)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/w/finish" {
			checkCookies(r, "rotated", "root")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"code":"busy"}}`)
			return
		}
		switch r.FormValue("action") {
		case "login":
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "root", Path: "/"})
			// No Path attribute: use the directory of /w/api.php.
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "initial", MaxAge: 600, HttpOnly: true})
			fmt.Fprint(w, `{"login":{"result":"Success","lgusername":"Alice"}}`)
		case "query":
			if r.FormValue("meta") == "tokens" {
				fmt.Fprint(w, `{"query":{"tokens":{"logintoken":"fixture"}}}`)
				return
			}
			checkCookies(r, "initial", "root")
			fmt.Fprint(w, `{"query":{"userinfo":{"id":1,"name":"Alice"}}}`)
		case "rotate":
			checkCookies(r, "initial", "root")
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "rotated", Path: "/w", MaxAge: 1200, HttpOnly: true})
			http.Redirect(w, r, "/w/finish", http.StatusFound)
		case "remove-path":
			checkCookies(r, "rotated", "root")
			w.Header().Add("Set-Cookie", "session=discard; Path=/; Domain=unrelated.example")
			http.SetCookie(w, &http.Cookie{Name: "session", Path: "/w", MaxAge: -1})
			fmt.Fprint(w, `{}`)
		case "remove-root":
			checkCookies(r, "root")
			http.SetCookie(w, &http.Cookie{Name: "session", Path: "/", Expires: time.Unix(0, 0)})
			fmt.Fprint(w, `{}`)
		default:
			t.Errorf("unexpected API request: %s", r.URL)
		}
	}))
	defer server.Close()
	ctx := context.Background()
	if err := run(ctx, []string{"login", "--endpoint", server.URL + "/w/api.php", "--username", "Alice@cli", "--profile", "scoped", "--password-stdin"}, strings.NewReader("fixture\n"), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	path, err := profilePath("scoped")
	if err != nil {
		t.Fatal(err)
	}
	request := func(action string) error {
		return run(ctx, []string{"api", "--profile", "scoped", "action=" + action}, strings.NewReader(""), io.Discard, io.Discard)
	}
	var httpErr *mwapi.HTTPError
	if err := request("rotate"); !errors.As(err, &httpErr) || httpErr.StatusCode != 503 {
		t.Fatalf("cookie rotation must preserve HTTP error: %v", err)
	}
	_, saved, err := loadClient(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Cookies) != 2 {
		t.Fatalf("rotating /w must replace its own record; got %d cookies", len(saved.Cookies))
	}
	rotated := saved.Cookies[1]
	if rotated.Path != "/w" || rotated.Value != "rotated" || rotated.MaxAge != 0 || rotated.Expires.Before(time.Now().Add(19*time.Minute)) || !rotated.HttpOnly {
		t.Error("rotation lost path, value, absolute expiry, or HttpOnly")
	}
	if err := request("remove-path"); err != nil {
		t.Fatal(err)
	}
	if err := request("remove-root"); err != nil {
		t.Fatal(err)
	}
	if err := request("check-empty"); !errors.Is(err, errInvalidProfile) {
		t.Fatalf("last deletion must not resurrect cookies: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var last session
	if err := json.Unmarshal(raw, &last); err != nil || len(last.Cookies) != 0 {
		t.Fatalf("empty snapshot not persisted: %v", err)
	}
}

func TestProfileJarScopeAndOrder(t *testing.T) {
	u, err := url.Parse("https://wiki.example.com/w/api.php")
	if err != nil {
		t.Fatal(err)
	}
	jar, err := newProfileJar(u)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(u, []*http.Cookie{
		{Name: "session", Value: "host", Path: "/w", Secure: true},
		{Name: "session", Value: "parent", Path: "/w", Domain: ".example.com"},
		{Name: "session", Value: "rotated-host", Path: "/w", Domain: ".WIKI.example.com", Secure: true},
		{Name: "session", Value: "bad", Path: "/w", Domain: ".com"},
		{Name: "outside", Value: "redirect-only", Path: "/other"},
		{Name: "expired", Value: "past", Path: "/w", Expires: time.Unix(0, 0)},
	})
	other, _ := url.Parse("https://other.example.com/w/api.php")
	jar.SetCookies(other, []*http.Cookie{{Name: "session", Value: "other", Path: "/w", Domain: ".example.com"}})
	if got := jar.Cookies(other); len(got) != 0 {
		t.Fatal("profile jar must not send to another origin")
	}
	snapshot := jar.snapshot()
	if len(snapshot) != 3 || snapshot[0].Value != "rotated-host" || snapshot[0].Domain != ".WIKI.example.com" || !snapshot[0].Secure || snapshot[1].Value != "parent" || snapshot[2].Value != "redirect-only" {
		t.Fatal("snapshot lost replacement, scope, or creation order")
	}
	path := filepath.Join(t.TempDir(), "profile.json")
	if err := saveProfile(path, session{Version: profileVersion, Endpoint: u.String(), Username: "Alice", Cookies: snapshot}); err != nil {
		t.Fatal(err)
	}
	c, restored, err := loadClient(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snapshot, restored.Cookies) {
		t.Fatal("reload changed cookie metadata")
	}
	got := c.jar.Cookies(u)
	if len(got) != 2 || got[0].Value != "rotated-host" || got[1].Value != "parent" {
		t.Fatal("restore changed matching or creation order")
	}
	redirect := *u
	redirect.Path = "/other/api.php"
	got = c.jar.Cookies(&redirect)
	if len(got) != 1 || got[0].Value != "redirect-only" {
		t.Fatal("same-origin redirect scope lost")
	}
}

func TestLoadClientRejectsLegacyAndExpiredProfiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.json")
	for _, version := range []int{0, profileVersion} {
		cookie := http.Cookie{Name: "session", Value: "fixture"}
		if version == profileVersion {
			cookie.Path = "/w"
			cookie.Expires = time.Unix(0, 0)
		}
		if err := saveProfile(path, session{Version: version, Endpoint: "https://wiki.example.com/w/api.php", Username: "Alice", Cookies: []http.Cookie{cookie}}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := loadClient(path); !errors.Is(err, errInvalidProfile) || !strings.Contains(err.Error(), "wiki login again") {
			t.Fatalf("expected a re-login for version %d: %v", version, err)
		}
	}
}
