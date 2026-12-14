package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	lbAPI      = "https://api.listenbrainz.org"
	lbLabs     = "https://labs.api.listenbrainz.org"
	bodyMost   = 4 << 20 // the most read of one answer
	tries      = 4
	firstRetry = 2 * time.Second
	gapLB      = 250 * time.Millisecond // least time between two ListenBrainz calls
	waitMost   = 5 * time.Minute        // the longest a rate limit is waited out
)

// errNoStats says ListenBrainz has not worked out the statistics yet.
var errNoStats = errors.New("ListenBrainz has no statistics for this range yet")

// seed is one of the user's top artists.
type seed struct {
	MBID    string
	Name    string
	Listens int
}

// limiter spaces calls to one service and waits out its rate limits.
type limiter struct {
	mu    sync.Mutex
	next  time.Time // no call before this
	gap   time.Duration
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) bool
}

func newLimiter(gap time.Duration) *limiter {
	return &limiter{gap: gap, now: time.Now, sleep: sleep}
}

// wait holds the caller until the next call is allowed.
func (l *limiter) wait(ctx context.Context) bool {
	l.mu.Lock()
	now := l.now()
	at := l.next
	if at.Before(now) {
		at = now
	}
	l.next = at.Add(l.gap)
	l.mu.Unlock()
	if d := at.Sub(now); d > 0 {
		return l.sleep(ctx, d)
	}
	return ctx.Err() == nil
}

// hold pushes the next call back by d.
func (l *limiter) hold(d time.Duration) {
	d = min(max(d, 0), waitMost)
	l.mu.Lock()
	defer l.mu.Unlock()
	if at := l.now().Add(d); at.After(l.next) {
		l.next = at
	}
}

// getter does GET calls with retries, backoff and a rate limiter.
type getter struct {
	client *http.Client
	lim    *limiter
	header func(*http.Request)
	// limits reads the service's own rate limit headers after each answer.
	limits func(*http.Response) time.Duration
	calls  int
	mu     sync.Mutex
}

// get returns the status and body of a GET, trying again after 429, 5xx
// and network errors. Other statuses are the caller's.
func (g *getter) get(ctx context.Context, u string) (int, []byte, error) {
	backoff := firstRetry
	var last error
	for try := 0; try < tries; try++ {
		if !g.lim.wait(ctx) {
			return 0, nil, ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "holyarrs-listenbrainz-discover/"+version)
		if g.header != nil {
			g.header(req)
		}
		g.mu.Lock()
		g.calls++
		g.mu.Unlock()
		resp, err := g.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil, ctx.Err()
			}
			last = plain(err)
			g.lim.hold(backoff)
			backoff *= 2
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, bodyMost))
		resp.Body.Close()
		wait := time.Duration(0)
		if g.limits != nil {
			wait = g.limits(resp)
		}
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			if wait <= 0 {
				wait = retryAfter(resp, 10*time.Second)
			}
			g.lim.hold(wait)
			last = errors.New("rate limited (429)")
			continue
		case resp.StatusCode >= 500:
			g.lim.hold(max(wait, backoff))
			backoff *= 2
			last = fmt.Errorf("status %d", resp.StatusCode)
			continue
		}
		if wait > 0 {
			g.lim.hold(wait)
		}
		if err != nil {
			return 0, nil, err
		}
		return resp.StatusCode, body, nil
	}
	return 0, nil, fmt.Errorf("gave up after %d tries: %w", tries, last)
}

func (g *getter) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

func retryAfter(resp *http.Response, def time.Duration) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	return def
}

// lbLimits reads MetaBrainz' X-RateLimit headers: when none are left, wait
// until the window resets.
func lbLimits(resp *http.Response) time.Duration {
	rem, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")))
	if err != nil || rem > 0 {
		return 0
	}
	if n, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset-In"))); err == nil && n >= 0 {
		return time.Duration(n)*time.Second + 500*time.Millisecond
	}
	return 10 * time.Second
}

// listenBrainz reads top artists and similar artists.
type listenBrainz struct {
	api, labs string
	g         *getter
}

func newListenBrainz(api, labs, token string, client *http.Client) *listenBrainz {
	g := &getter{client: client, lim: newLimiter(gapLB), limits: lbLimits}
	if token != "" {
		// MetaBrainz asks more and more often for a token, so it always goes.
		g.header = func(r *http.Request) { r.Header.Set("Authorization", "Token "+token) }
	}
	return &listenBrainz{api: strings.TrimRight(api, "/"), labs: strings.TrimRight(labs, "/"), g: g}
}

// topArtists returns the user's top artists for a range, most listened first.
func (lb *listenBrainz) topArtists(ctx context.Context, user, rng string, count int) ([]seed, error) {
	u := fmt.Sprintf("%s/1/stats/user/%s/artists?range=%s&count=%d", lb.api, url.PathEscape(user), url.QueryEscape(rng), count)
	status, body, err := lb.g.get(ctx, u)
	if err != nil {
		return nil, fmt.Errorf("ListenBrainz statistics: %w", err)
	}
	switch status {
	case http.StatusOK:
	case http.StatusNoContent:
		return nil, errNoStats
	case http.StatusNotFound:
		return nil, fmt.Errorf("ListenBrainz has no user %q", user)
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, errors.New("ListenBrainz refused the user token; check lb_token")
	default:
		return nil, fmt.Errorf("ListenBrainz statistics: status %d: %s", status, apiMessage(body))
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil, errNoStats
	}
	var out struct {
		Payload struct {
			Artists []struct {
				MBID    string `json:"artist_mbid"`
				Name    string `json:"artist_name"`
				Listens int    `json:"listen_count"`
			} `json:"artists"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("ListenBrainz statistics could not be read: %w", err)
	}
	seeds := make([]seed, 0, len(out.Payload.Artists))
	for _, a := range out.Payload.Artists {
		s := seed{Name: strings.TrimSpace(a.Name), Listens: max(a.Listens, 0)}
		if validMBID(a.MBID) {
			s.MBID = strings.ToLower(a.MBID)
		}
		seeds = append(seeds, s)
	}
	if len(seeds) == 0 {
		return nil, errNoStats
	}
	return seeds, nil
}

// labsRow is one similar artist as the Labs API gives it.
type labsRow struct {
	MBID      string   `json:"artist_mbid"`
	Name      string   `json:"name"`
	Score     *float64 `json:"score"`
	Reference string   `json:"reference_mbid"`
}

// similarArtists asks the Labs API which artists are like one artist. Scores
// are divided by the best one, so they run from 0 to 1.
func (lb *listenBrainz) similarArtists(ctx context.Context, mbid, algorithm string) ([]similar, error) {
	u := fmt.Sprintf("%s/similar-artists/json?artist_mbids=%s&algorithm=%s", lb.labs, url.QueryEscape(mbid), url.QueryEscape(algorithm))
	status, body, err := lb.g.get(ctx, u)
	if err != nil {
		return nil, fmt.Errorf("ListenBrainz Labs: %w", err)
	}
	switch status {
	case http.StatusOK:
	case http.StatusNoContent, http.StatusNotFound:
		return nil, nil
	case http.StatusBadRequest:
		return nil, fmt.Errorf("ListenBrainz Labs refused the call (is the algorithm still offered?): %s", apiMessage(body))
	default:
		return nil, fmt.Errorf("ListenBrainz Labs: status %d: %s", status, apiMessage(body))
	}
	rows, err := parseLabs(body)
	if err != nil {
		return nil, fmt.Errorf("ListenBrainz Labs answer could not be read: %w", err)
	}
	best := 0.0
	for _, r := range rows {
		if r.Score != nil && *r.Score > best {
			best = *r.Score
		}
	}
	seen := map[string]bool{strings.ToLower(mbid): true}
	var out []similar
	for _, r := range rows {
		id := strings.ToLower(r.MBID)
		if !validMBID(id) || seen[id] || r.Score == nil || *r.Score <= 0 || best <= 0 {
			continue
		}
		seen[id] = true
		out = append(out, similar{MBID: id, Name: strings.TrimSpace(r.Name), Score: *r.Score / best, Source: "listenbrainz"})
	}
	return out, nil
}

// parseLabs reads the rows from either a plain list or the older form, a
// list of {"type": "dataset", "data": [...]} blocks.
func parseLabs(body []byte) ([]labsRow, error) {
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil, nil
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	var rows []labsRow
	for _, item := range raw {
		var block struct {
			Type string    `json:"type"`
			Data []labsRow `json:"data"`
		}
		if json.Unmarshal(item, &block) == nil && block.Data != nil {
			rows = append(rows, block.Data...)
			continue
		}
		var r labsRow
		if json.Unmarshal(item, &r) == nil && r.MBID != "" {
			rows = append(rows, r)
		}
	}
	return rows, nil
}

// apiMessage is the error text of an answer, short and on one line.
func apiMessage(body []byte) string {
	var e struct {
		Error   any    `json:"error"`
		Message string `json:"message"`
	}
	msg := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &e) == nil {
		if e.Message != "" {
			msg = e.Message
		} else if s, ok := e.Error.(string); ok && s != "" {
			msg = s
		}
	}
	return oneLine(msg, 200)
}

// oneLine folds s onto one line and cuts it to about most bytes.
func oneLine(s string, most int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > most {
		cut := most
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "…"
	}
	return s
}

// plain is a connection error without the address.
func plain(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
