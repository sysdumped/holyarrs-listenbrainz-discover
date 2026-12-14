package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"
)

//go:embed page/index.html
var pageHTML []byte

const (
	firstRunDelay = 20 * time.Second // let HolyArrs settle after a start
	retryRun      = time.Hour        // after a failed run
	waitStats     = 6 * time.Hour    // while ListenBrainz has no statistics
	tick          = 10 * time.Minute // the longest one wait lasts
	libraryFresh  = 2 * time.Minute  // how long the page reuses the Library list
	pageTitle     = "ListenBrainz Discover"
)

type app struct {
	cfg config
	d   *discoverer
	ha  *holyarrs
	st  *store
	log *log.Logger
	now func() time.Time

	mu      sync.Mutex
	nextRun time.Time
	libAt   time.Time
	lib     map[string]bool
}

func (a *app) run(ctx context.Context) {
	go a.ha.declarePage(ctx, pageTitle)
	go a.ha.servePages(ctx, a.serve)

	next := a.st.lastRun().Add(a.cfg.Every)
	if earliest := a.now().Add(firstRunDelay); next.Before(earliest) {
		next = earliest
	}
	for {
		a.setNext(next)
		for {
			left := next.Sub(a.now())
			if left <= 0 {
				break
			}
			if !sleep(ctx, min(left, tick)) {
				return
			}
		}
		err := a.d.run(ctx)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errWaitStats) {
			a.log.Printf("ListenBrainz has no statistics for %s yet; asking again in %s", a.cfg.User, min(waitStats, a.cfg.Every))
			next = a.now().Add(min(waitStats, a.cfg.Every))
		} else if err != nil {
			a.log.Printf("run: %v", err)
			next = a.now().Add(min(retryRun, a.cfg.Every))
		} else {
			sugg, _, info := a.st.snapshot()
			a.log.Printf("run: %d suggestions from %d top artists (%d ListenBrainz calls, %d Last.fm calls, %d from the cache)",
				len(sugg), info.Seeds, info.LBCalls, info.LastFM, info.Cached)
			next = a.now().Add(a.cfg.Every)
		}
		if err := a.st.save(); err != nil {
			a.log.Printf("state could not be saved: %v", err)
		}
	}
}

func (a *app) setNext(t time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.nextRun = t
}

// inLibrary gives the Library's artists, read again at most every two
// minutes, so an artist added since the last run leaves the page at once.
func (a *app) inLibrary(ctx context.Context) map[string]bool {
	a.mu.Lock()
	if a.lib != nil && a.now().Sub(a.libAt) < libraryFresh {
		lib := a.lib
		a.mu.Unlock()
		return lib
	}
	a.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	sets, err := a.d.ha.artists(cctx)
	if err != nil {
		return nil
	}
	lib := sets.Library
	for m := range sets.NeverAdd {
		lib[m] = true
	}
	a.mu.Lock()
	a.lib, a.libAt = lib, a.now()
	a.mu.Unlock()
	return lib
}

// pageData is what the page draws.
type pageData struct {
	Lang        string       `json:"lang"`
	User        string       `json:"user"`
	Range       string       `json:"range"`
	KeepDays    int          `json:"keep_days"`
	RestDays    int          `json:"rest_days"`
	LastFM      bool         `json:"lastfm"`
	Now         time.Time    `json:"now"`
	NextRun     time.Time    `json:"next_run,omitzero"`
	Run         runInfo      `json:"run"`
	Suggestions []suggestion `json:"suggestions"`
	Seeds       []seedView   `json:"seeds"`
}

func (a *app) data(ctx context.Context) pageData {
	sugg, seeds, info := a.st.snapshot()
	now := a.now()
	lib := a.inLibrary(ctx)
	live := make([]suggestion, 0, len(sugg))
	for _, s := range sugg {
		if now.Before(s.Expires) && !lib[s.MBID] && !a.cfg.Ignore[s.MBID] {
			live = append(live, s)
		}
	}
	if seeds == nil {
		seeds = []seedView{}
	}
	a.mu.Lock()
	next := a.nextRun
	a.mu.Unlock()
	return pageData{
		Lang: a.cfg.Language, User: a.cfg.User, Range: a.cfg.Range,
		KeepDays: a.cfg.KeepDays, RestDays: a.cfg.RestDays, LastFM: a.cfg.LastFMKey != "",
		Now: now, NextRun: next, Run: info, Suggestions: live, Seeds: seeds,
	}
}

// serve answers one page file.
func (a *app) serve(ctx context.Context, file string) fileAnswer {
	if file != "index.html" {
		return fileAnswer{Status: http.StatusNotFound}
	}
	b, err := json.Marshal(a.data(ctx)) // escapes <, > and &, so it is safe in a script
	if err != nil {
		return fileAnswer{Status: http.StatusInternalServerError}
	}
	body := bytes.Replace(pageHTML, []byte("/*DATA*/null"), b, 1)
	return fileAnswer{Status: http.StatusOK, Type: "text/html; charset=utf-8", Body: body}
}
