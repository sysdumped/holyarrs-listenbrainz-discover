package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	lastFMAPI   = "https://ws.audioscrobbler.com/2.0/"
	gapLastFM   = time.Second // Last.fm asks for at most one call a second
	lastFMLimit = 50
)

// Last.fm error codes that matter here.
const (
	lfNotFound    = 6
	lfBadKey      = 10
	lfSuspended   = 26
	lfRateLimited = 29
)

// errLastFMKey says Last.fm refused the API key; the run stops asking it.
var errLastFMKey = errors.New("Last.fm refused the API key; check lastfm_key")

type lastFM struct {
	api, key string
	g        *getter
}

func newLastFM(api, key string, client *http.Client) *lastFM {
	return &lastFM{api: api, key: key, g: &getter{client: client, lim: newLimiter(gapLastFM)}}
}

// similarArtists asks Last.fm by MusicBrainz id first, then by name. Only
// artists with a MusicBrainz id are kept.
func (lf *lastFM) similarArtists(ctx context.Context, mbid, name string) ([]similar, error) {
	if validMBID(mbid) {
		out, err := lf.ask(ctx, url.Values{"mbid": {mbid}}, mbid)
		if err == nil && len(out) > 0 {
			return out, nil
		}
		if err != nil && !errors.Is(err, errNotFound) {
			return nil, err
		}
	}
	if strings.TrimSpace(name) == "" {
		return nil, nil
	}
	out, err := lf.ask(ctx, url.Values{"artist": {name}, "autocorrect": {"1"}}, mbid)
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	return out, err
}

var errNotFound = errors.New("not found")

func (lf *lastFM) ask(ctx context.Context, q url.Values, self string) ([]similar, error) {
	q.Set("method", "artist.getsimilar")
	q.Set("api_key", lf.key)
	q.Set("format", "json")
	q.Set("limit", strconv.Itoa(lastFMLimit))
	for try := 0; ; try++ {
		status, body, err := lf.g.get(ctx, lf.api+"?"+q.Encode())
		if err != nil {
			return nil, fmt.Errorf("Last.fm: %w", err)
		}
		var e struct {
			Error   int    `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &e)
		switch {
		case e.Error == lfNotFound:
			return nil, errNotFound
		case e.Error == lfBadKey || e.Error == lfSuspended || status == http.StatusForbidden && e.Error == 0:
			return nil, errLastFMKey
		case e.Error == lfRateLimited && try < 2:
			lf.g.lim.hold(10 * time.Second)
			continue
		case e.Error != 0:
			return nil, fmt.Errorf("Last.fm error %d: %s", e.Error, oneLine(e.Message, 200))
		case status != http.StatusOK:
			return nil, fmt.Errorf("Last.fm: status %d", status)
		}
		return parseLastFM(body, self)
	}
}

func parseLastFM(body []byte, self string) ([]similar, error) {
	var out struct {
		Similar struct {
			Artist []struct {
				Name  string          `json:"name"`
				MBID  string          `json:"mbid"`
				Match json.RawMessage `json:"match"`
			} `json:"artist"`
		} `json:"similarartists"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("Last.fm answer could not be read: %w", err)
	}
	seen := map[string]bool{strings.ToLower(self): true}
	var res []similar
	for _, a := range out.Similar.Artist {
		id := strings.ToLower(strings.TrimSpace(a.MBID))
		m := number(a.Match)
		if !validMBID(id) || seen[id] || m <= 0 {
			continue
		}
		seen[id] = true
		res = append(res, similar{MBID: id, Name: strings.TrimSpace(a.Name), Score: min(m, 1), Source: "lastfm"})
	}
	return res, nil
}

// number reads a JSON number that may come as a string, as Last.fm sends it.
func number(raw json.RawMessage) float64 {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return f
}
