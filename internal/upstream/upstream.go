// Package upstream is the rate-limited, retrying Polygon client.
package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/larytet/polygon/internal/telemetry"
)

// Response is a raw upstream answer.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// Upstream is the interface the proxy depends on (NFR-M1).
type Upstream interface {
	// Get performs one logical call (with retries). path starts with "/".
	Get(ctx context.Context, path string, q url.Values) (*Response, error)
	Calls() int64
}

var ErrRateWait = errors.New("rate limiter wait exceeded")

type Options struct {
	BaseURL     string
	APIKey      string
	RPS         float64
	Burst       int
	Concurrency int
	MaxRetries  int
	WaitTimeout time.Duration
	BackoffBase time.Duration
	HTTP        *http.Client
	CallLog     func(path string, status int, d time.Duration)
	Telemetry   *telemetry.Telemetry
}

type Client struct {
	o     Options
	lim   *rate.Limiter
	sem   chan struct{}
	calls atomic.Int64
}

func New(o Options) *Client {
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: 60 * time.Second}
	}
	if o.Telemetry == nil {
		o.Telemetry = telemetry.Noop()
	}
	if o.BackoffBase == 0 {
		o.BackoffBase = 500 * time.Millisecond
	}
	return &Client{o: o, lim: rate.NewLimiter(rate.Limit(o.RPS), o.Burst), sem: make(chan struct{}, o.Concurrency)}
}

func (c *Client) Calls() int64 { return c.calls.Load() }

// Get sends the request with the API key in an Authorization header, so the key never lands in a URL or error.
func (c *Client) Get(ctx context.Context, path string, q url.Values) (*Response, error) {
	q = cloneWithout(q, "apiKey")
	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var last *Response
	for attempt := 0; ; attempt++ {
		wctx, cancel := context.WithTimeout(ctx, c.o.WaitTimeout)
		err := c.lim.Wait(wctx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			c.o.Telemetry.Error("rate_wait_timeout")
			return nil, ErrRateWait
		}
		resp, err := c.once(ctx, path, q)
		retry := err != nil || resp.Status == 429 || resp.Status >= 500
		if !retry {
			return resp, nil
		}
		if err == nil {
			last = resp
		}
		reason := "5xx"
		if err != nil {
			reason = "network"
		} else if resp.Status == 429 {
			reason = "429"
		}
		if attempt >= c.o.MaxRetries {
			if last != nil {
				return last, nil
			}
			return nil, fmt.Errorf("upstream request failed: %s", c.scrub(err))
		}
		c.o.Telemetry.Retry(reason)
		wait := c.o.BackoffBase << uint(attempt)
		wait += time.Duration(rand.Int63n(int64(wait)/2 + 1))
		if resp != nil && resp.Status == 429 {
			if ra, e := strconv.Atoi(resp.Header.Get("Retry-After")); e == nil {
				wait = time.Duration(ra) * time.Second
			}
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *Client) once(ctx context.Context, path string, q url.Values) (*Response, error) {
	c.calls.Add(1)
	u := strings.TrimRight(c.o.BaseURL, "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.o.APIKey)
	start := time.Now()
	resp, err := c.o.HTTP.Do(req)
	if err != nil {
		c.o.Telemetry.Upstream(endpointClass(path), 0, time.Since(start))
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	c.o.Telemetry.Upstream(endpointClass(path), resp.StatusCode, time.Since(start))
	if c.o.CallLog != nil {
		c.o.CallLog(path, resp.StatusCode, time.Since(start))
	}
	if err != nil {
		return nil, err
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: body}, nil
}

func (c *Client) scrub(err error) string {
	if err == nil {
		return ""
	}
	return strings.ReplaceAll(err.Error(), c.o.APIKey, "***")
}

func cloneWithout(q url.Values, drop string) url.Values {
	out := url.Values{}
	for k, v := range q {
		if k != drop {
			out[k] = append([]string(nil), v...)
		}
	}
	return out
}

func endpointClass(path string) string {
	if strings.HasPrefix(path, "/v2/aggs/") {
		return "aggs"
	}
	return "other"
}
