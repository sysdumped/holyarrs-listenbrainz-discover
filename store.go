package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	cacheTTL  = 7 * 24 * time.Hour // how long similar artists of one seed are kept
	cacheMost = 2000               // seeds kept in the cache
	shownMost = 2000               // suggestions remembered
)

// similar is one artist like a seed. Score is from 0 to 1.
type similar struct {
	MBID   string  `json:"mbid"`
	Name   string  `json:"name"`
	Score  float64 `json:"score"`
	Source string  `json:"source"` // listenbrainz or lastfm
}

// simEntry is the cached list of artists like one seed.
type simEntry struct {
	Fetched time.Time `json:"fetched"`
	Items   []similar `json:"items"`
}

// shown is a suggestion that is, or was, on the page. Once it has been there
// KeepDays it rests for RestDays, unless its score grows by half.
type shown struct {
	Name      string    `json:"name"`
	First     time.Time `json:"first"`
	Last      time.Time `json:"last"`
	Score     float64   `json:"score"`
	RestUntil time.Time `json:"rest_until,omitzero"`
}

// suggestion is one artist on the page.
type suggestion struct {
	MBID    string    `json:"mbid"`
	Name    string    `json:"name"`
	Score   int       `json:"score"` // shown points, raw score x 100
	Raw     float64   `json:"raw"`
	Because []string  `json:"because"` // seed names, strongest first
	Seeds   int       `json:"seeds"`   // how many seeds it is like
	Sources []string  `json:"sources"`
	First   time.Time `json:"first"`
	Expires time.Time `json:"expires"`
}

// seedView is one top artist the last run used.
type seedView struct {
	MBID    string `json:"mbid,omitempty"`
	Name    string `json:"name"`
	Listens int    `json:"listens"`
}

// runInfo is what the last run did.
type runInfo struct {
	At         time.Time `json:"at,omitzero"`
	OK         bool      `json:"ok"`
	Note       string    `json:"note,omitempty"`
	Range      string    `json:"range,omitempty"` // the range really used
	Seeds      int       `json:"seeds"`
	Candidates int       `json:"candidates"`
	Excluded   int       `json:"excluded"`
	LBCalls    int       `json:"lb_calls"`
	LastFM     int       `json:"lastfm_calls"`
	Cached     int       `json:"cached"`
}

type storeData struct {
	Similar     map[string]*simEntry `json:"similar"`
	Shown       map[string]*shown    `json:"shown"`
	Suggestions []suggestion         `json:"suggestions"`
	Seeds       []seedView           `json:"seeds"`
	Run         runInfo              `json:"run"`
}

// store keeps the cache and the suggestions in a JSON file in the data folder.
type store struct {
	path string
	mu   sync.Mutex
	d    storeData
}

func emptyData() storeData {
	return storeData{Similar: map[string]*simEntry{}, Shown: map[string]*shown{}}
}

func openStore(path string) (*store, error) {
	s := &store{path: path, d: emptyData()}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	var d storeData
	if err := json.Unmarshal(b, &d); err != nil {
		return s, err
	}
	if d.Similar == nil {
		d.Similar = map[string]*simEntry{}
	}
	if d.Shown == nil {
		d.Shown = map[string]*shown{}
	}
	s.d = d
	return s, nil
}

// save writes the file whole, through a temporary file.
func (s *store) save() error {
	s.mu.Lock()
	b, err := json.Marshal(s.d)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// cached gives the fresh similar list of a seed.
func (s *store) cached(seed string, now time.Time) ([]similar, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.d.Similar[seed]
	if !ok || now.Sub(e.Fetched) > cacheTTL || now.Before(e.Fetched) {
		return nil, false
	}
	return e.Items, true
}

func (s *store) putSimilar(seed string, items []similar, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.d.Similar[seed] = &simEntry{Fetched: now, Items: items}
}

// prune drops stale cache entries and forgotten suggestions.
func (s *store) prune(now time.Time, restDays int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, e := range s.d.Similar {
		if now.Sub(e.Fetched) > cacheTTL {
			delete(s.d.Similar, k)
		}
	}
	trimOldest(s.d.Similar, cacheMost, func(e *simEntry) time.Time { return e.Fetched })
	for k, v := range s.d.Shown {
		// Gone from the page and past its rest: nothing left to remember.
		if now.After(v.RestUntil) && now.Sub(v.Last) > time.Duration(restDays+30)*24*time.Hour {
			delete(s.d.Shown, k)
		}
	}
	trimOldest(s.d.Shown, shownMost, func(v *shown) time.Time { return v.Last })
}

func trimOldest[T any](m map[string]T, most int, at func(T) time.Time) {
	extra := len(m) - most
	if extra <= 0 {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return at(m[keys[i]]).Before(at(m[keys[j]])) })
	for _, k := range keys[:extra] {
		delete(m, k)
	}
}

// snapshot copies what the page shows.
func (s *store) snapshot() ([]suggestion, []seedView, runInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]suggestion(nil), s.d.Suggestions...), append([]seedView(nil), s.d.Seeds...), s.d.Run
}

func (s *store) lastRun() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.d.Run.At
}
