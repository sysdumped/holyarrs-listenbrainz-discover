package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	pagesHook = "/api/v1/plugin-hooks/pages"
	ownedPath = "/api/v1/titles/owned"
	neverPath = "/api/v1/never-add"
)

var errRefused = errors.New("refused")

// holyarrs calls HolyArrs with the plugin token.
type holyarrs struct {
	base, token string
	client      *http.Client
	log         *log.Logger
}

func newHolyArrs(base, token string, l *log.Logger) *holyarrs {
	return &holyarrs{base: strings.TrimRight(base, "/"), token: token, log: l,
		// HolyArrs is on loopback, which never goes through the proxy.
		client: &http.Client{Timeout: 40 * time.Second, Transport: &http.Transport{Proxy: nil}}}
}

func (h *holyarrs) do(ctx context.Context, method, path string, in any) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+h.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, err
	}
	return resp, nil
}

// put sends the page list.
func (h *holyarrs) put(ctx context.Context, path string, in any) error {
	resp, err := h.do(ctx, http.MethodPut, path, in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return errRefused
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

type job struct {
	ID      string          `json:"id"`
	Op      string          `json:"op"`
	Payload json.RawMessage `json:"payload"`
}

// next waits for one page request; nil when none came.
func (h *holyarrs) next(ctx context.Context) (*job, error) {
	resp, err := h.do(ctx, http.MethodGet, pagesHook, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil, nil
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, errRefused
	default:
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var j job
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&j); err != nil || j.ID == "" {
		return nil, errors.New("a page request could not be read")
	}
	return &j, nil
}

// fileAnswer is a page file; Body goes as base64, as Go writes []byte.
type fileAnswer struct {
	Status int    `json:"status"`
	Type   string `json:"type,omitempty"`
	Body   []byte `json:"body,omitempty"`
}

func (h *holyarrs) reply(ctx context.Context, id string, a fileAnswer) error {
	resp, err := h.do(ctx, http.MethodPost, pagesHook, map[string]any{"job": id, "data": a})
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// declarePage adds the page under Plugins, trying again until HolyArrs
// takes it.
func (h *holyarrs) declarePage(ctx context.Context, title string) {
	pages := []map[string]string{{"id": "discover", "title": title, "file": "index.html"}}
	wait := time.Second
	for ctx.Err() == nil {
		err := h.put(ctx, pagesHook, pages)
		if err == nil {
			h.log.Print("the page is ready under Plugins")
			return
		}
		if errors.Is(err, errRefused) {
			h.log.Print("HolyArrs refused the page; approve pages.add on the Plugins page")
			return
		}
		h.log.Printf("the page could not be added yet: %v", err)
		if !sleep(ctx, wait) {
			return
		}
		wait = min(2*wait, time.Minute)
	}
}

// servePages answers page file requests until ctx ends.
func (h *holyarrs) servePages(ctx context.Context, serve func(ctx context.Context, file string) fileAnswer) {
	slots := make(chan struct{}, 4)
	var wait time.Duration
	for ctx.Err() == nil {
		began := time.Now()
		j, err := h.next(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if errors.Is(err, errRefused) {
				wait = time.Minute
				h.log.Printf("HolyArrs refused the page hook; approve pages.add on the Plugins page. Asking again in %s", wait)
			} else {
				wait = min(max(2*wait, time.Second), time.Minute)
				h.log.Printf("HolyArrs did not answer (%v); asking again in %s", err, wait)
			}
			if !sleep(ctx, wait) {
				return
			}
			continue
		}
		wait = 0
		if j == nil {
			if time.Since(began) < time.Second && !sleep(ctx, time.Second) {
				return
			}
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		go func(j job) {
			defer func() { <-slots }()
			a := fileAnswer{Status: http.StatusNotFound}
			var in struct {
				Path string `json:"path"`
			}
			if j.Op == "file" && json.Unmarshal(j.Payload, &in) == nil {
				a = serve(ctx, in.Path)
			}
			if err := h.reply(ctx, j.ID, a); err != nil && ctx.Err() == nil {
				h.log.Printf("a page request could not be answered: %v", err)
			}
		}(*j)
	}
}

// artistSets are the artists HolyArrs already has or must never add.
type artistSets struct {
	Library  map[string]bool
	NeverAdd map[string]bool
}

// artists reads the Library's artists and the Never-add list, by MusicBrainz id.
func (h *holyarrs) artists(ctx context.Context) (artistSets, error) {
	out := artistSets{Library: map[string]bool{}, NeverAdd: map[string]bool{}}
	var owned struct {
		Items []struct {
			Kind string `json:"kind"`
			MBID string `json:"mbid"`
		} `json:"items"`
	}
	if err := h.getJSON(ctx, ownedPath, &owned); err != nil {
		return out, fmt.Errorf("the Library could not be read: %w", err)
	}
	for _, it := range owned.Items {
		if it.Kind == "artist" && validMBID(it.MBID) {
			out.Library[strings.ToLower(it.MBID)] = true
		}
	}
	var never struct {
		List []struct {
			Kind string            `json:"kind"`
			IDs  map[string]string `json:"ids"`
		} `json:"never_add"`
	}
	if err := h.getJSON(ctx, neverPath, &never); err != nil {
		return out, fmt.Errorf("the Never-add list could not be read: %w", err)
	}
	for _, n := range never.List {
		if id := n.IDs["musicbrainz"]; n.Kind == "artist" && validMBID(id) {
			out.NeverAdd[strings.ToLower(id)] = true
		}
	}
	return out, nil
}

func (h *holyarrs) getJSON(ctx context.Context, path string, v any) error {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := h.do(cctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("%w: approve library.read on the Plugins page", errRefused)
	case resp.StatusCode/100 != 2:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fmt.Errorf("status %d: %s", resp.StatusCode, oneLine(string(b), 200))
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(v)
}
