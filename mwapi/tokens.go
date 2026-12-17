package mwapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type PostWithTokenOptions struct {
	TokenName string
	Retry     int
	NoCache   bool
}

func (c *Client) InvalidateToken(tokenType TokenType) {
	c.mu.Lock()
	delete(c.tokens, tokenType)
	c.mu.Unlock()
}

func (c *Client) InvalidateAllTokens() {
	c.mu.Lock()
	c.tokens = map[TokenType]string{}
	c.mu.Unlock()
}

// Internal signal: the caller that led a shared fetch canceled its context.
var errTokenLeaderCanceled = errors.New("token fetch canceled by its leader")

func (c *Client) GetToken(ctx context.Context, tokenType TokenType) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		c.mu.Lock()
		tok := c.tokens[tokenType]
		c.mu.Unlock()
		if tok != "" {
			return tok, nil
		}
		result := c.sf.DoChan("token:"+string(tokenType), func() (any, error) {
			c.mu.Lock()
			tok := c.tokens[tokenType]
			c.mu.Unlock()
			if tok != "" {
				return tok, nil
			}
			tokens, err := c.FetchTokens(ctx, tokenType)
			if canceled := ctx.Err(); canceled != nil && (errors.Is(err, canceled) || errors.Is(err, context.Cause(ctx))) {
				return "", errTokenLeaderCanceled
			}
			return tokens[tokenType], err
		})

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case r := <-result:
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if r.Err == errTokenLeaderCanceled {
				// A live waiter starts or joins a new fetch with a live context.
				continue
			}
			return r.Val.(string), r.Err
		}
	}
}

func (c *Client) PostWithToken(ctx context.Context, tokenType TokenType, p map[string]any, opt *PostWithTokenOptions) (*Response, error) {
	tokenName := "token"
	retry := c.tokenRetry
	noCache := false
	if opt != nil {
		if opt.TokenName != "" {
			tokenName = opt.TokenName
		}
		if opt.Retry > 0 {
			retry = opt.Retry
		}
		if opt.NoCache {
			noCache = true
		}
	}

	np, err := normalizeParams(p)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for attempt := 0; attempt < retry; attempt++ {
		if attempt > 0 || noCache {
			c.InvalidateToken(tokenType)
		}

		tok, err := c.GetToken(ctx, tokenType)
		if err != nil {
			return nil, err
		}
		np.Values.Set(tokenName, tok)

		resp, err := c.do(ctx, http.MethodPost, np, RetryPolicy{})
		if err == nil {
			// Even when throwOnApiError=false, token errors can appear in envelope.
			if code := responseErrorCode(resp); isTokenErrorCode(code) {
				lastErr = &MediaWikiApiError{
					Code:       code,
					Message:    "token error",
					HTTPStatus: resp.StatusCode,
					Response:   resp,
				}
				continue
			}
			return resp, nil
		}

		lastErr = err
		if e, ok := err.(*MediaWikiApiError); ok && isTokenErrorCode(e.Code) {
			continue
		}
		return resp, err
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("token retry exhausted")
	}
	return nil, fmt.Errorf("token retry exhausted: %w", lastErr)
}

func responseErrorCode(resp *Response) string {
	if resp == nil {
		return ""
	}
	if resp.Error != nil {
		return resp.Error.Code
	}
	if len(resp.Errors) > 0 {
		return resp.Errors[0].Code
	}
	return ""
}

// GetFreshToken invalidates the cached token before fetching it.
func (c *Client) GetFreshToken(ctx context.Context, t TokenType) (string, error) {
	c.InvalidateToken(t)
	return c.GetToken(ctx, t)
}

// FetchTokens requests all types in one Action API call and populates the cache.
func (c *Client) FetchTokens(ctx context.Context, types ...TokenType) (map[TokenType]string, error) {
	out := make(map[TokenType]string, len(types))
	if len(types) == 0 {
		return out, nil
	}
	values := make([]string, len(types))
	for i, t := range types {
		values[i] = string(t)
	}
	resp, err := c.Get(ctx, map[string]any{"action": "query", "meta": "tokens", "type": strings.Join(values, "|")})
	if err != nil {
		return nil, err
	}
	if apiErr := responseApiError(resp); apiErr != nil {
		return nil, apiErr
	}
	var r struct {
		Query struct {
			Tokens map[string]string `json:"tokens"`
		} `json:"query"`
	}
	if err := resp.Into(&r); err != nil {
		return nil, err
	}
	for _, t := range types {
		value := r.Query.Tokens[strings.ToLower(string(t))+"token"]
		if value == "" {
			return nil, fmt.Errorf("missing %s token", t)
		}
		out[t] = value
	}
	c.mu.Lock()
	for t, v := range out {
		c.tokens[t] = v
	}
	c.mu.Unlock()
	return out, nil
}
