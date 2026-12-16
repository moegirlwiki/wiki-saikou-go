package mwapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"
	"golang.org/x/sync/singleflight"
)

type Option func(*Client)

func WithUserAgent(ua string) Option {
	return func(c *Client) {
		if ua != "" {
			c.ua = ua
		}
	}
}

func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			clone := *hc
			c.hc = &clone
		}
	}
}

func WithTransport(rt http.RoundTripper) Option {
	return func(c *Client) {
		if c.hc == nil {
			return
		}
		if rt != nil {
			c.hc.Transport = rt
		}
	}
}

func WithTimeout(d time.Duration) Option {
	return func(c *Client) {
		if c.hc == nil {
			return
		}
		if d >= 0 {
			c.hc.Timeout = d
		}
	}
}

func WithThrowOnApiError(v bool) Option {
	return func(c *Client) {
		c.throwOnApiError = v
	}
}

func WithKeepLogin(v bool) Option {
	return func(c *Client) {
		c.keepLogin = v
	}
}

func WithReloginRetry(n int) Option {
	return func(c *Client) {
		if n >= 0 {
			c.reloginRetry = n
		}
	}
}

func WithTokenRetry(n int) Option {
	return func(c *Client) {
		if n > 0 {
			c.tokenRetry = n
		}
	}
}

// WithRetryPolicy enables automatic retries for GET requests. POST retries
// require an explicit per-request policy, since a write may have committed.
func WithRetryPolicy(policy RetryPolicy) Option {
	return func(c *Client) { c.retryPolicy = policy }
}

type Client struct {
	retryPolicy RetryPolicy
	endpoint    *url.URL
	hc          *http.Client
	ua          string
	ownsJar     bool

	throwOnApiError bool
	keepLogin       bool
	reloginRetry    int
	tokenRetry      int

	mu     sync.Mutex
	tokens map[TokenType]string
	sf     singleflight.Group

	loggedInUser string
	loginUser    string
	loginPass    string
}

func New(endpoint string, opts ...Option) *Client {
	c, err := NewClient(endpoint, opts...)
	if err != nil {
		panic(err)
	}
	return c
}

func newJar() http.CookieJar {
	jar, _ := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	return jar
}

func NewClient(endpoint string, opts ...Option) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return nil, fmt.Errorf("expected an absolute HTTP(S) endpoint without credentials")
	}
	hc := &http.Client{Timeout: 30 * time.Second}

	c := &Client{
		endpoint:        u,
		hc:              hc,
		ua:              "mwapi-go/0.2",
		throwOnApiError: false,
		keepLogin:       true,
		reloginRetry:    3,
		tokenRetry:      3,
		tokens:          map[TokenType]string{},
	}

	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}

	if c.hc.Jar == nil {
		c.ownsJar = true
		c.hc.Jar = newJar()
	}
	// Keep the caller's transport, jar and redirect policy. Never replay
	// credentials or POST bodies to a different origin.
	policy := c.hc.CheckRedirect
	c.hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != u.Scheme || !strings.EqualFold(req.URL.Host, u.Host) || req.URL.User != nil {
			return http.ErrUseLastResponse
		}
		if policy != nil {
			return policy(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return c, nil
}

func (c *Client) Get(ctx context.Context, p any) (*Response, error) {
	return c.GetWithOptions(ctx, p, nil)
}

func (c *Client) Post(ctx context.Context, p any) (*Response, error) {
	return c.PostWithOptions(ctx, p, nil)
}

type RequestOptions struct {
	Retry *RetryPolicy
}

func (c *Client) GetWithOptions(ctx context.Context, p any, opt *RequestOptions) (*Response, error) {
	policy := c.retryPolicy
	if opt != nil && opt.Retry != nil {
		policy = *opt.Retry
	}
	np, err := normalizeParams(p)
	if err != nil {
		return nil, err
	}
	return c.do(ctx, http.MethodGet, np, policy)
}

func (c *Client) PostWithOptions(ctx context.Context, p any, opt *RequestOptions) (*Response, error) {
	var policy RetryPolicy
	if opt != nil && opt.Retry != nil {
		policy = *opt.Retry
	}
	np, err := normalizeParams(p)
	if err != nil {
		return nil, err
	}
	return c.do(ctx, http.MethodPost, np, policy)
}

func (c *Client) do(ctx context.Context, method string, np normalizedParams, policy RetryPolicy) (*Response, error) {
	action := np.Values.Get("action")
	login := action == "login" || (action == "query" && np.Values.Get("meta") == "tokens" && strings.Contains(np.Values.Get("type"), "login"))
	remaining := 0
	if c.keepLogin && !login && action != "logout" {
		c.mu.Lock()
		user := c.loggedInUser
		c.mu.Unlock()
		if user != "" && np.Values.Get("assertuser") == "" {
			// A token retry reuses np. Keep the generated assertion local.
			np.Values = maps.Clone(np.Values)
			np.Values.Set("assertuser", user)
			remaining = c.reloginRetry
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Build a multipart body only once. The standard request's GetBody
	// replays the encoded bytes, even when the original file was a stream.
	req, err := c.buildRequest(ctx, method, np)
	if err != nil {
		return nil, err
	}
	return executeRetry(ctx, policy, func() (*Response, error) {
		for {
			attempt := req.Clone(ctx)
			if req.GetBody != nil {
				body, err := req.GetBody()
				if err != nil {
					return nil, err
				}
				attempt.Body = body
			}
			resp, err := c.doOnce(attempt)
			if err != nil {
				return resp, err
			}
			apiErr := responseApiError(resp)
			if apiErr == nil {
				return resp, nil
			}
			if remaining > 0 && isAssertUserFailedCode(apiErr.Code) {
				remaining--
				if err := c.Relogin(ctx); err != nil {
					return resp, errors.Join(apiErr, err)
				}
				continue
			}
			if c.throwOnApiError || isAssertUserFailedCode(apiErr.Code) {
				return resp, apiErr
			}
			return resp, nil
		}
	})
}

func (c *Client) doOnce(req *http.Request) (*Response, error) {
	c.mu.Lock()
	hc := c.hc
	c.mu.Unlock()
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	const maxBody = 32 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if len(body) > maxBody {
		body = nil
		err = fmt.Errorf("response exceeds %d bytes", maxBody)
	}
	resp := &Response{StatusCode: res.StatusCode, Header: res.Header.Clone(), Raw: json.RawMessage(body)}
	// The envelope is optional: Action API callers may request XML etc.
	if err == nil {
		_ = decodeEnvelope(body, &resp.Envelope)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		if apiErr := responseApiError(resp); apiErr != nil {
			err = apiErr
		}
		return resp, &HTTPError{StatusCode: res.StatusCode, Header: resp.Header, Cause: err}
	}
	return resp, err
}

func (c *Client) buildRequest(ctx context.Context, method string, np normalizedParams) (*http.Request, error) {
	base := *c.endpoint
	baseQuery := base.Query()

	if method == http.MethodGet {
		merged := mergeQuery(baseQuery, np.Values, nil)
		base.RawQuery = merged.Encode()
		req, err := http.NewRequestWithContext(ctx, method, base.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", c.ua)
		return req, nil
	}

	// POST: body wins if the same key exists in endpoint query.
	if len(np.Values) > 0 {
		for k := range np.Values {
			baseQuery.Del(k)
		}
	}
	base.RawQuery = baseQuery.Encode()

	var body io.Reader
	contentType := "application/x-www-form-urlencoded"

	if len(np.Files) == 0 {
		body = strings.NewReader(np.Values.Encode())
	} else {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		for k, vs := range np.Values {
			for _, v := range vs {
				if err := w.WriteField(k, v); err != nil {
					return nil, err
				}
			}
		}
		for i, f := range np.Files {
			if f.File.Reader == nil {
				return nil, fmt.Errorf("nil upload reader for %s", f.Field)
			}
			filename := f.File.Filename
			if filename == "" {
				filename = f.Field
			}
			header := make(textproto.MIMEHeader)
			header.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": f.Field, "filename": filename}))
			contentType := f.File.ContentType
			if contentType == "" {
				contentType = "application/octet-stream"
			}
			if _, _, err := mime.ParseMediaType(contentType); err != nil || strings.ContainsAny(contentType, "\r\n") {
				return nil, fmt.Errorf("invalid content type for %s", f.Field)
			}
			header.Set("Content-Type", contentType)
			fw, err := w.CreatePart(header)
			if err != nil {
				_ = w.Close()
				return nil, err
			}
			start := buf.Len()
			if _, err := io.Copy(fw, f.File.Reader); err != nil {
				_ = w.Close()
				return nil, err
			}
			// A bad token requires re-encoding the form with a new value.
			// Reuse the bytes already written, not a second file-sized snapshot.
			np.Files[i].File.Reader = bytes.NewReader(buf.Bytes()[start:])
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		body = &buf
		contentType = w.FormDataContentType()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", c.ua)
	return req, nil
}

func mergeQuery(base url.Values, overlay url.Values, omitKeys map[string]struct{}) url.Values {
	out := url.Values{}
	for k, vs := range base {
		if omitKeys != nil {
			if _, ok := omitKeys[k]; ok {
				continue
			}
		}
		for _, v := range vs {
			out.Add(k, v)
		}
	}
	for k, vs := range overlay {
		if omitKeys != nil {
			if _, ok := omitKeys[k]; ok {
				continue
			}
		}
		// For safety, use Set (single value) for overlay.
		if len(vs) > 0 {
			out.Set(k, vs[0])
		}
	}
	return out
}

func responseApiError(r *Response) *MediaWikiApiError {
	if r.Error == nil && len(r.Errors) == 0 {
		return nil
	}
	var code, msg string
	var errs []MWError
	if r.Error != nil {
		code = r.Error.Code
		msg = firstNonEmpty(r.Error.Info, r.Error.Text)
		errs = append(errs, *r.Error)
	}
	if len(r.Errors) > 0 {
		if code == "" {
			code = r.Errors[0].Code
		}
		if msg == "" {
			msg = firstNonEmpty(r.Errors[0].Info, r.Errors[0].Text)
		}
		errs = append(errs, r.Errors...)
	}
	if msg == "" {
		msg = "MediaWiki API error"
	}
	return &MediaWikiApiError{
		Code:       code,
		Message:    msg,
		HTTPStatus: r.StatusCode,
		Errors:     errs,
		Response:   r,
	}
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
