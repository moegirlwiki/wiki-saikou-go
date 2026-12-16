package main

import (
	"math"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

type cookieKey struct{ name, domain, path string }

// profileJar keeps one ordered snapshot of cookie scope and expiration.
// A short-lived standard jar selects cookies for each request.
type profileJar struct {
	origin  url.URL
	host    string
	mu      sync.Mutex
	records []http.Cookie
}

func standardJar() *cookiejar.Jar {
	jar, _ := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	return jar
}

func newProfileJar(origin *url.URL) (*profileJar, error) {
	host, err := idna.Punycode.ToASCII(strings.TrimSuffix(origin.Hostname(), "."))
	if err != nil {
		return nil, err
	}
	return &profileJar{origin: *origin, host: strings.ToLower(host)}, nil
}

func (j *profileJar) sameOrigin(u *url.URL) bool {
	return u.Scheme == j.origin.Scheme && strings.EqualFold(u.Host, j.origin.Host) && u.User == nil
}

func (j *profileJar) Cookies(u *url.URL) []*http.Cookie {
	if !j.sameOrigin(u) {
		return nil
	}
	jar := standardJar()
	for _, c := range j.snapshot() {
		jar.SetCookies(&j.origin, []*http.Cookie{&c})
	}
	return jar.Cookies(u)
}

func (j *profileJar) key(c http.Cookie) cookieKey {
	domain := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
	if c.Domain == "" {
		domain = j.host
	}
	return cookieKey{c.Name, domain, c.Path}
}

// Probe the scope using the same jar. Test an unexpired copy so an expired
// Set-Cookie can still delete an existing accepted record.
func (j *profileJar) accepts(c http.Cookie) bool {
	if c.Valid() != nil {
		return false
	}
	u := j.origin
	u.Scheme, u.Path = "https", c.Path
	c.Expires, c.MaxAge = time.Time{}, 0
	probe := standardJar()
	probe.SetCookies(&u, []*http.Cookie{&c})
	return len(probe.Cookies(&u)) == 1
}

func (j *profileJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if !j.sameOrigin(u) {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	j.prune(now)
	for _, cookie := range cookies {
		c := *cookie
		c.Raw, c.RawExpires, c.Unparsed = "", "", nil
		if !strings.HasPrefix(c.Path, "/") {
			c.Path = "/"
			if i := strings.LastIndex(u.Path, "/"); i > 0 {
				c.Path = u.Path[:i]
			}
		}
		if !j.accepts(c) {
			continue
		}
		// Save an absolute expiration so opening a profile cannot extend it.
		if c.MaxAge > 0 {
			seconds := min(int64(c.MaxAge), math.MaxInt64/int64(time.Second))
			c.Expires = now.Add(time.Duration(seconds) * time.Second).UTC()
		} else if c.MaxAge < 0 {
			c.Expires = time.Unix(0, 0).UTC()
		}
		c.MaxAge = 0
		key := j.key(c)
		i := slices.IndexFunc(j.records, func(old http.Cookie) bool { return j.key(old) == key })
		switch {
		case expired(c, now):
			if i >= 0 {
				j.records = slices.Delete(j.records, i, i+1)
			}
		case i < 0:
			j.records = append(j.records, c)
		default:
			// Replacement keeps its original creation order, like the jar.
			j.records[i] = c
		}
	}
}

func expired(c http.Cookie, now time.Time) bool {
	return !c.Expires.IsZero() && !c.Expires.After(now)
}

func (j *profileJar) prune(now time.Time) {
	j.records = slices.DeleteFunc(j.records, func(c http.Cookie) bool { return expired(c, now) })
}

func (j *profileJar) snapshot() []http.Cookie {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.prune(time.Now())
	return append([]http.Cookie(nil), j.records...)
}
