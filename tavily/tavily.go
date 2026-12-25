// Package tavily searches the web through Tavily's search API (POST /search).
package tavily

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is Tavily's API.
	DefaultBaseURL = "https://api.tavily.com"
	// DefaultMaxResults is how many results a Query without MaxResults asks
	// for.
	DefaultMaxResults = 5
	// MaxResults is the most results one Query gets.
	MaxResults = 10
	// DefaultTimeout bounds one Search: a context without a deadline must
	// not wait forever on a server that never answers.
	DefaultTimeout = 30 * time.Second

	// maxBody bounds Tavily's reply: a page of results, never megabytes.
	maxBody = 2 << 20
)

// Depth is how deep Tavily searches.
type Depth string

const (
	// DepthBasic is enough for most questions; Tavily's default.
	DepthBasic Depth = "basic"
	// DepthAdvanced returns more relevant extracts, slower and at twice the
	// credits.
	DepthAdvanced Depth = "advanced"
)

var (
	topics     = []string{"general", "news"}
	timeRanges = []string{"day", "week", "month", "year"}
	depths     = []Depth{DepthBasic, DepthAdvanced}
)

var (
	// ErrUnauthorized is in the chain of an Error for a key Tavily refuses.
	ErrUnauthorized = errors.New("tavily: key refused")
	// ErrLimit is in the chain of an Error for a rate limit or a plan out of
	// credits.
	ErrLimit = errors.New("tavily: rate or credit limit reached")
)

// Error is a non-200 answer of Tavily. The status says what went wrong; Body
// is only the start of the reply, which may echo the request.
type Error struct {
	Status int
	Body   string
}

func (e *Error) Error() string {
	return fmt.Sprintf("tavily answered %d: %s", e.Status, e.Body)
}

// Is matches ErrUnauthorized (401, 403) and ErrLimit (429, and Tavily's own
// 432 and 433 for a plan or pay-as-you-go limit).
func (e *Error) Is(target error) bool {
	switch e.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return target == ErrUnauthorized
	case http.StatusTooManyRequests, 432, 433:
		return target == ErrLimit
	}
	return false
}

// Client searches with one Tavily key. Safe for concurrent use.
type Client struct {
	key     string
	baseURL string
	http    *http.Client
	maxBody int64
	timeout time.Duration
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sets the client for every request; default http.DefaultClient.
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		if h != nil {
			c.http = h
		}
	}
}

// WithBaseURL points the client at another server (a test server).
func WithBaseURL(base string) Option {
	return func(c *Client) {
		if base = strings.TrimRight(strings.TrimSpace(base), "/"); base != "" {
			c.baseURL = base
		}
	}
}

// WithTimeout bounds one Search, reply included; default DefaultTimeout.
func WithTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.timeout = d
		}
	}
}

// New returns a client for the Tavily key.
func New(key string, opts ...Option) *Client {
	c := &Client{key: key, baseURL: DefaultBaseURL, http: http.DefaultClient, maxBody: maxBody, timeout: DefaultTimeout}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Query is one search.
type Query struct {
	// Text is the search engine query.
	Text string
	// MaxResults: 0 is DefaultMaxResults, more than MaxResults is lowered to
	// it.
	MaxResults int
	// Depth: empty leaves Tavily's default, basic.
	Depth Depth
	// Topic is "general" (Tavily's default when empty) or "news" for recent
	// events and reporting.
	Topic string
	// TimeRange keeps only results published within "day", "week", "month"
	// or "year" back from today; empty is no limit.
	TimeRange string
}

// Result is one hit.
type Result struct {
	Title string
	URL   string
	// Content is Tavily's extract of the page.
	Content string
	// Score is Tavily's relevance, 0 to 1.
	Score float64
	// PublishedDate as Tavily reports it, mostly for news; empty when
	// unknown.
	PublishedDate string
}

type request struct {
	Query       string `json:"query"`
	MaxResults  int    `json:"max_results"`
	SearchDepth Depth  `json:"search_depth,omitempty"`
	Topic       string `json:"topic,omitempty"`
	TimeRange   string `json:"time_range,omitempty"`
}

type response struct {
	Results []struct {
		Title         string  `json:"title"`
		URL           string  `json:"url"`
		Content       string  `json:"content"`
		Score         float64 `json:"score"`
		PublishedDate string  `json:"published_date"`
	} `json:"results"`
}

// Search runs the query and returns Tavily's results in its order, best
// first. A hit without a URL is left out; no hits is an empty list, no error.
func (c *Client) Search(ctx context.Context, q Query) ([]Result, error) {
	req, err := q.request()
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/search", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("tavily unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
	if resp.StatusCode != http.StatusOK {
		// Whatever came of the body, the status says it.
		return nil, &Error{Status: resp.StatusCode, Body: fmt.Sprintf("%.200s", strings.TrimSpace(string(raw)))}
	}
	if err != nil {
		return nil, fmt.Errorf("tavily reply unreadable: %w", err)
	}
	if int64(len(raw)) > c.maxBody {
		// Cut JSON would only read as unreadable: say what happened.
		return nil, errors.New("tavily reply too large; ask for fewer results or basic depth")
	}
	var out response
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("tavily reply unreadable: %w", err)
	}
	results := make([]Result, 0, len(out.Results))
	for _, r := range out.Results {
		link := strings.TrimSpace(r.URL)
		if link == "" {
			continue
		}
		results = append(results, Result{
			Title:         strings.TrimSpace(r.Title),
			URL:           link,
			Content:       strings.TrimSpace(r.Content),
			Score:         r.Score,
			PublishedDate: strings.TrimSpace(r.PublishedDate),
		})
	}
	return results, nil
}

// request checks the query before it costs a credit.
func (q Query) request() (request, error) {
	req := request{
		Query:       strings.TrimSpace(q.Text),
		MaxResults:  q.MaxResults,
		SearchDepth: Depth(strings.ToLower(strings.TrimSpace(string(q.Depth)))),
		Topic:       strings.ToLower(strings.TrimSpace(q.Topic)),
		TimeRange:   strings.ToLower(strings.TrimSpace(q.TimeRange)),
	}
	switch {
	case req.Query == "":
		return request{}, errors.New("tavily: query is required")
	case req.MaxResults < 0:
		return request{}, fmt.Errorf("tavily: max results must be between 1 and %d", MaxResults)
	case req.MaxResults == 0:
		req.MaxResults = DefaultMaxResults
	case req.MaxResults > MaxResults:
		req.MaxResults = MaxResults
	}
	switch {
	case req.SearchDepth != "" && !slices.Contains(depths, req.SearchDepth):
		return request{}, errors.New("tavily: depth must be basic or advanced")
	case req.Topic != "" && !slices.Contains(topics, req.Topic):
		return request{}, fmt.Errorf("tavily: topic must be one of %s", strings.Join(topics, ", "))
	case req.TimeRange != "" && !slices.Contains(timeRanges, req.TimeRange):
		return request{}, fmt.Errorf("tavily: time range must be one of %s", strings.Join(timeRanges, ", "))
	}
	return req, nil
}
