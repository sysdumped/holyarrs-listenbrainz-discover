package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Artist ids used in the tests.
const (
	seedA  = "aaaaaaaa-0000-4000-8000-000000000001"
	seedB  = "aaaaaaaa-0000-4000-8000-000000000002"
	seedC  = "aaaaaaaa-0000-4000-8000-000000000003"
	simX   = "bbbbbbbb-0000-4000-8000-000000000001"
	simY   = "bbbbbbbb-0000-4000-8000-000000000002"
	simZ   = "bbbbbbbb-0000-4000-8000-000000000003"
	simW   = "bbbbbbbb-0000-4000-8000-000000000004"
	owned  = "cccccccc-0000-4000-8000-000000000001"
	never  = "cccccccc-0000-4000-8000-000000000002"
	ignore = "cccccccc-0000-4000-8000-000000000003"
	fmOnly = "dddddddd-0000-4000-8000-000000000001"
)

// fakeLB is ListenBrainz and its Labs API in one server.
type fakeLB struct {
	mu        sync.Mutex
	statsCode int              // 0 means 200
	artists   []map[string]any // the top artists, for every range
	byRange   map[string][]map[string]any
	ranges    []string // ranges asked, in order
	similar   map[string][]map[string]any
	labsFail  map[string]int // seed to status
	limited   int            // answer this many calls 429 first
	calls     map[string]int // path kind to count
	tokens    []string
	srv       *httptest.Server
}

func newFakeLB(t *testing.T) *fakeLB {
	f := &fakeLB{similar: map[string][]map[string]any{}, labsFail: map[string]int{}, calls: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeLB) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = append(f.tokens, r.Header.Get("Authorization"))
	if f.limited > 0 {
		f.limited--
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset-In", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	w.Header().Set("X-RateLimit-Remaining", "20")
	switch {
	case strings.HasPrefix(r.URL.Path, "/1/stats/user/"):
		f.calls["stats"]++
		rng := r.URL.Query().Get("range")
		f.ranges = append(f.ranges, rng)
		if list, ok := f.byRange[rng]; ok {
			if list == nil {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"payload": map[string]any{"artists": list}})
			return
		}
		if f.statsCode == http.StatusNoContent {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if f.statsCode != 0 {
			w.WriteHeader(f.statsCode)
			fmt.Fprint(w, `{"code":404,"error":"Cannot find user: nobody"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"payload": map[string]any{"artists": f.artists, "range": r.URL.Query().Get("range")}})
	case r.URL.Path == "/similar-artists/json":
		f.calls["labs"]++
		id := r.URL.Query().Get("artist_mbids")
		if code := f.labsFail[id]; code != 0 {
			w.WriteHeader(code)
			return
		}
		_ = json.NewEncoder(w).Encode(f.similar[id])
	default:
		http.NotFound(w, r)
	}
}

// fakeLastFM answers artist.getSimilar.
type fakeLastFM struct {
	mu    sync.Mutex
	byID  map[string][]map[string]any
	byNme map[string][]map[string]any
	code  int // a Last.fm error code to answer with
	asks  []string
	srv   *httptest.Server
}

func newFakeLastFM(t *testing.T) *fakeLastFM {
	f := &fakeLastFM{byID: map[string][]map[string]any{}, byNme: map[string][]map[string]any{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		q := r.URL.Query()
		f.asks = append(f.asks, q.Get("mbid")+q.Get("artist"))
		if q.Get("api_key") != "fm-key" || f.code == lfBadKey {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"error":10,"message":"Invalid API key"}`)
			return
		}
		list, ok := f.byID[q.Get("mbid")]
		if q.Get("artist") != "" {
			list, ok = f.byNme[q.Get("artist")]
		}
		if !ok {
			fmt.Fprint(w, `{"error":6,"message":"The artist you supplied could not be found"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"similarartists": map[string]any{"artist": list}})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// fakeLibrary stands in for HolyArrs.
type fakeLibrary struct {
	sets artistSets
	err  error
}

func (f *fakeLibrary) artists(context.Context) (artistSets, error) {
	if f.err != nil {
		return artistSets{}, f.err
	}
	cp := artistSets{Library: map[string]bool{}, NeverAdd: map[string]bool{}}
	for k := range f.sets.Library {
		cp.Library[k] = true
	}
	for k := range f.sets.NeverAdd {
		cp.NeverAdd[k] = true
	}
	return cp, nil
}

func noSleep(ctx context.Context, d time.Duration) bool { return ctx.Err() == nil }

type rig struct {
	lb  *fakeLB
	fm  *fakeLastFM
	lib *fakeLibrary
	d   *discoverer
	now time.Time
	log *strings.Builder
}

func testConfig() config {
	return config{User: "listener", Token: "lb-token", Range: "month", Seeds: 25, Suggestions: 10, MinScore: 0,
		MinSimilar: 5, Every: 24 * time.Hour, KeepDays: 14, RestDays: 90, Ignore: map[string]bool{}, Algorithm: defaultAlgorithm, Language: "en"}
}

func newRig(t *testing.T, cfg config) *rig {
	t.Helper()
	r := &rig{lb: newFakeLB(t), fm: newFakeLastFM(t), lib: &fakeLibrary{sets: artistSets{Library: map[string]bool{}, NeverAdd: map[string]bool{}}},
		now: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), log: &strings.Builder{}}
	st, err := openStore(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	lb := newListenBrainz(r.lb.srv.URL, r.lb.srv.URL, cfg.Token, http.DefaultClient)
	lb.g.lim.sleep = noSleep
	r.d = &discoverer{cfg: cfg, lb: lb, ha: r.lib, st: st, log: log.New(r.log, "", 0), now: func() time.Time { return r.now }}
	if cfg.LastFMKey != "" {
		lf := newLastFM(r.fm.srv.URL, cfg.LastFMKey, http.DefaultClient)
		lf.g.lim.sleep = noSleep
		r.d.lf = lf
	}
	return r
}

func artist(mbid, name string, listens int) map[string]any {
	return map[string]any{"artist_mbid": mbid, "artist_name": name, "listen_count": listens}
}

func labs(mbid, name string, score float64) map[string]any {
	return map[string]any{"artist_mbid": mbid, "name": name, "score": score, "reference_mbid": "x"}
}

func (r *rig) suggestions() []suggestion {
	s, _, _ := r.d.st.snapshot()
	return s
}

func names(s []suggestion) string {
	var out []string
	for _, x := range s {
		out = append(out, fmt.Sprintf("%s:%d", x.Name, x.Score))
	}
	return strings.Join(out, " ")
}

func TestScoreWeightsSeedsAndRewardsSharedArtists(t *testing.T) {
	cfg := testConfig()
	cfg.MinSimilar = 0
	r := newRig(t, cfg)
	r.lb.artists = []map[string]any{artist(seedA, "Seed A", 100), artist(seedB, "Seed B", 50)}
	r.lb.similar[seedA] = []map[string]any{labs(simX, "X", 200), labs(simY, "Y", 100)}
	r.lb.similar[seedB] = []map[string]any{labs(simY, "Y", 40), labs(simZ, "Z", 80)}
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	// X: 1.0*1 = 100. Y: (0.5*1 + 0.5*0.5) * 1.25 = 0.9375 → 94. Z: 1.0*0.5 = 50.
	if got := names(r.suggestions()); got != "X:100 Y:94 Z:50" {
		t.Fatalf("suggestions %q", got)
	}
	y := r.suggestions()[1]
	if y.Seeds != 2 || strings.Join(y.Because, ",") != "Seed A,Seed B" {
		t.Fatalf("Y reasons %+v", y)
	}
	if y.Expires != r.now.Add(14*24*time.Hour) {
		t.Fatalf("expires %v", y.Expires)
	}
	for _, tok := range r.lb.tokens {
		if tok != "Token lb-token" {
			t.Fatalf("authorization %q", tok)
		}
	}
}

func TestExclusions(t *testing.T) {
	cfg := testConfig()
	cfg.MinSimilar = 0
	cfg.Ignore = map[string]bool{ignore: true}
	r := newRig(t, cfg)
	r.lib.sets.Library[owned] = true
	r.lib.sets.NeverAdd[never] = true
	r.lb.artists = []map[string]any{artist(seedA, "Seed A", 10), artist(seedB, "Seed B", 10)}
	r.lb.similar[seedA] = []map[string]any{
		labs(owned, "Owned", 10), labs(never, "Never", 9), labs(ignore, "Ignored", 8),
		labs(seedB, "Seed B", 7), labs(simX, "X", 6), labs("not-an-id", "Bad", 5),
	}
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := names(r.suggestions()); got != "X:60" {
		t.Fatalf("suggestions %q", got)
	}
	_, _, info := r.d.st.snapshot()
	if info.Excluded != 4 {
		t.Fatalf("excluded %d", info.Excluded)
	}
}

func TestMinScoreAndLimit(t *testing.T) {
	cfg := testConfig()
	cfg.MinSimilar, cfg.MinScore, cfg.Suggestions = 0, 30, 2
	r := newRig(t, cfg)
	r.lb.artists = []map[string]any{artist(seedA, "Seed A", 10)}
	r.lb.similar[seedA] = []map[string]any{labs(simX, "X", 10), labs(simY, "Y", 8), labs(simZ, "Z", 5), labs(simW, "W", 2)}
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := names(r.suggestions()); got != "X:100 Y:80" {
		t.Fatalf("suggestions %q", got)
	}
}

func TestLastFMFallbackOnlyWhenTooFew(t *testing.T) {
	cfg := testConfig()
	cfg.LastFMKey = "fm-key"
	cfg.MinSimilar = 2
	r := newRig(t, cfg)
	r.lb.artists = []map[string]any{artist(seedA, "Seed A", 10), artist(seedB, "Seed B", 10), artist(seedC, "Seed C", 10)}
	r.lb.similar[seedA] = []map[string]any{labs(simX, "X", 10), labs(simY, "Y", 5)} // enough
	r.lb.similar[seedB] = []map[string]any{labs(simZ, "Z", 10)}                     // too few: Last.fm by id
	// Seed C: none on ListenBrainz and unknown by id at Last.fm, so by name.
	r.fm.byID[seedB] = []map[string]any{
		{"name": "Z", "mbid": simZ, "match": "0.9"}, {"name": "FM", "mbid": fmOnly, "match": "0.5"},
		{"name": "No id", "mbid": "", "match": "1"},
	}
	r.fm.byNme["Seed C"] = []map[string]any{{"name": "W", "mbid": simW, "match": "0.4"}}
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.fm.asks, "|"); got != seedB+"|"+seedC+"|Seed C" {
		t.Fatalf("Last.fm asked %q", got)
	}
	got := map[string]suggestion{}
	for _, s := range r.suggestions() {
		got[s.Name] = s
	}
	if s := got["FM"]; s.Score != 50 || strings.Join(s.Sources, ",") != "lastfm" {
		t.Fatalf("FM %+v", s)
	}
	if s := got["Z"]; s.Score != 100 || strings.Join(s.Sources, ",") != "listenbrainz" {
		t.Fatalf("Z kept ListenBrainz' score: %+v", s)
	}
	if _, ok := got["W"]; !ok {
		t.Fatal("W from the by-name fallback is missing")
	}
	if _, ok := got["No id"]; ok {
		t.Fatal("an artist without an MBID was suggested")
	}
}

func TestLastFMNotAskedWithoutKey(t *testing.T) {
	r := newRig(t, testConfig()) // MinSimilar 5, no key
	r.lb.artists = []map[string]any{artist(seedA, "Seed A", 10)}
	r.lb.similar[seedA] = []map[string]any{labs(simX, "X", 10)}
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.fm.asks) != 0 || len(r.suggestions()) != 1 {
		t.Fatalf("asks %v, suggestions %v", r.fm.asks, r.suggestions())
	}
}

func TestBadLastFMKeyStopsAsking(t *testing.T) {
	cfg := testConfig()
	cfg.LastFMKey = "wrong"
	r := newRig(t, cfg)
	r.lb.artists = []map[string]any{artist(seedA, "Seed A", 10), artist(seedB, "Seed B", 10)}
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.fm.asks) != 1 || !strings.Contains(r.log.String(), "refused the API key") {
		t.Fatalf("asks %v, log %q", r.fm.asks, r.log.String())
	}
	if strings.Contains(r.log.String(), "wrong") {
		t.Fatal("the key reached the log")
	}
}

func TestCacheSavesCalls(t *testing.T) {
	cfg := testConfig()
	cfg.MinSimilar = 0
	r := newRig(t, cfg)
	r.lb.artists = []map[string]any{artist(seedA, "Seed A", 10), artist(seedB, "Seed B", 5)}
	r.lb.similar[seedA] = []map[string]any{labs(simX, "X", 10)}
	r.lb.similar[seedB] = []map[string]any{labs(simY, "Y", 10)}
	for day := 0; day < 3; day++ {
		if err := r.d.run(context.Background()); err != nil {
			t.Fatal(err)
		}
		r.now = r.now.Add(24 * time.Hour)
	}
	if r.lb.calls["labs"] != 2 || r.lb.calls["stats"] != 3 {
		t.Fatalf("calls %v", r.lb.calls)
	}
	r.now = r.now.Add(5 * 24 * time.Hour) // past the 7-day TTL
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.lb.calls["labs"] != 4 {
		t.Fatalf("calls after TTL %v", r.lb.calls)
	}
}

func TestFailedLabsCallIsNotCached(t *testing.T) {
	cfg := testConfig()
	cfg.MinSimilar = 0
	r := newRig(t, cfg)
	r.lb.artists = []map[string]any{artist(seedA, "Seed A", 10)}
	r.lb.labsFail[seedA] = http.StatusBadGateway
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	first := r.lb.calls["labs"]
	if first != tries {
		t.Fatalf("labs tried %d times, want %d", first, tries)
	}
	delete(r.lb.labsFail, seedA)
	r.lb.similar[seedA] = []map[string]any{labs(simX, "X", 10)}
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.lb.calls["labs"] != first+1 || len(r.suggestions()) != 1 {
		t.Fatalf("calls %v suggestions %v", r.lb.calls, r.suggestions())
	}
}

func TestEmptyStatsKeepTheList(t *testing.T) {
	cfg := testConfig()
	cfg.MinSimilar = 0
	r := newRig(t, cfg)
	r.lb.artists = []map[string]any{artist(seedA, "Seed A", 10)}
	r.lb.similar[seedA] = []map[string]any{labs(simX, "X", 10)}
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"204", "empty"} {
		if mode == "204" {
			r.lb.statsCode = http.StatusNoContent
		} else {
			r.lb.statsCode = 0
			r.lb.artists = nil
		}
		r.lb.ranges = nil
		if err := r.d.run(context.Background()); !errors.Is(err, errWaitStats) {
			t.Fatalf("%s: %v", mode, err)
		}
		_, _, info := r.d.st.snapshot()
		if len(r.suggestions()) != 1 || !info.OK || !strings.Contains(info.Note, "no statistics") {
			t.Fatalf("%s: suggestions %v info %+v", mode, r.suggestions(), info)
		}
		if got := strings.Join(r.lb.ranges, ","); got != "month,this_month,all_time" {
			t.Fatalf("%s: ranges asked %s", mode, got)
		}
	}
}

func TestEmptyRangeFallsBack(t *testing.T) {
	cfg := testConfig()
	cfg.MinSimilar, cfg.Range = 0, "quarter"
	r := newRig(t, cfg)
	r.lb.byRange = map[string][]map[string]any{
		"quarter":    nil, // the last whole quarter, before the first listen
		"this_month": {artist(seedA, "Seed A", 10)},
	}
	r.lb.similar[seedA] = []map[string]any{labs(simX, "X", 10)}
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, _, info := r.d.st.snapshot()
	if info.Range != "this_month" || len(r.suggestions()) != 1 || strings.Join(r.lb.ranges, ",") != "quarter,this_month" {
		t.Fatalf("info %+v ranges %v suggestions %v", info, r.lb.ranges, r.suggestions())
	}
	if !strings.Contains(r.log.String(), "no quarter statistics yet; using this_month") {
		t.Fatalf("log %q", r.log.String())
	}
}

func TestErrorsAreReported(t *testing.T) {
	r := newRig(t, testConfig())
	r.lb.statsCode = http.StatusNotFound
	if err := r.d.run(context.Background()); err == nil || !strings.Contains(err.Error(), "no user") {
		t.Fatalf("err %v", err)
	}
	r.lb.statsCode = 0
	r.lb.artists = []map[string]any{artist(seedA, "Seed A", 10)}
	r.lib.err = fmt.Errorf("%w: approve library.read", errRefused)
	err := r.d.run(context.Background())
	_, _, info := r.d.st.snapshot()
	if err == nil || info.OK || !strings.Contains(info.Note, "library.read") {
		t.Fatalf("err %v info %+v", err, info)
	}
}

func TestRateLimitIsWaitedOut(t *testing.T) {
	cfg := testConfig()
	cfg.MinSimilar = 0
	r := newRig(t, cfg)
	var waited atomic.Int64
	r.d.lb.g.lim.sleep = func(ctx context.Context, d time.Duration) bool { waited.Add(int64(d)); return true }
	r.lb.limited = 2
	r.lb.artists = []map[string]any{artist(seedA, "Seed A", 10)}
	r.lb.similar[seedA] = []map[string]any{labs(simX, "X", 10)}
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.suggestions()) != 1 || waited.Load() == 0 {
		t.Fatalf("suggestions %v waited %v", r.suggestions(), time.Duration(waited.Load()))
	}
}

func TestLBLimitsHeader(t *testing.T) {
	h := http.Header{}
	h.Set("X-RateLimit-Remaining", "0")
	h.Set("X-RateLimit-Reset-In", "7")
	if d := lbLimits(&http.Response{Header: h}); d != 7500*time.Millisecond {
		t.Fatalf("wait %v", d)
	}
	h.Set("X-RateLimit-Remaining", "3")
	if d := lbLimits(&http.Response{Header: h}); d != 0 {
		t.Fatalf("wait %v", d)
	}
}

func TestLimiterSpacesCalls(t *testing.T) {
	now := time.Unix(1000, 0)
	var waits []time.Duration
	l := newLimiter(time.Second)
	l.now = func() time.Time { return now }
	l.sleep = func(ctx context.Context, d time.Duration) bool { waits = append(waits, d); return true }
	for i := 0; i < 3; i++ {
		l.wait(context.Background())
	}
	if fmt.Sprint(waits) != "[1s 2s]" {
		t.Fatalf("waits %v", waits)
	}
}

func TestSuggestionsExpireAndRest(t *testing.T) {
	cfg := testConfig()
	cfg.MinSimilar, cfg.KeepDays, cfg.RestDays = 0, 3, 10
	r := newRig(t, cfg)
	r.lb.artists = []map[string]any{artist(seedA, "Seed A", 10)}
	r.lb.similar[seedA] = []map[string]any{labs(simX, "X", 10), labs(simY, "Y", 5)}
	day := func() string {
		if err := r.d.run(context.Background()); err != nil {
			t.Fatal(err)
		}
		got := names(r.suggestions())
		r.now = r.now.Add(24 * time.Hour)
		return got
	}
	for i := 0; i < 3; i++ {
		if got := day(); got != "X:100 Y:50" {
			t.Fatalf("day %d: %q", i, got)
		}
	}
	// Day 3: both have been shown three days, so they rest.
	if got := day(); got != "" {
		t.Fatalf("day 3: %q", got)
	}
	// Y's score more than doubles: it may come back before its rest ends.
	r.lb.similar[seedA] = []map[string]any{labs(simX, "X", 10), labs(simY, "Y", 10)}
	r.d.st.mu.Lock()
	delete(r.d.st.d.Similar, seedA) // drop the cache so the new scores count
	r.d.st.mu.Unlock()
	if got := day(); got != "Y:100" {
		t.Fatalf("day 4: %q", got)
	}
	// After the rest X is back, with a new date.
	r.now = r.now.Add(10 * 24 * time.Hour)
	got := day()
	if !strings.Contains(got, "X:100") {
		t.Fatalf("after rest: %q", got)
	}
	for _, s := range r.suggestions() {
		if s.Name == "X" && !s.Expires.After(r.now) {
			t.Fatalf("X kept its old date: %v", s.Expires)
		}
	}
}

func TestSeedsWithoutMBIDAreSkipped(t *testing.T) {
	cfg := testConfig()
	cfg.MinSimilar = 0
	r := newRig(t, cfg)
	r.lb.artists = []map[string]any{{"artist_name": "Unknown", "listen_count": 99}, artist(seedA, "Seed A", 10)}
	r.lb.similar[seedA] = []map[string]any{labs(simX, "X", 10)}
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Seed A is weighted against the top listen count, including Unknown's.
	if got := names(r.suggestions()); got != "X:10" || r.lb.calls["labs"] != 1 {
		t.Fatalf("suggestions %q calls %v", got, r.lb.calls)
	}
	if !strings.Contains(r.log.String(), "1 top artists have no MusicBrainz id") {
		t.Fatalf("log %q", r.log.String())
	}
}

func TestParseLabsBothShapes(t *testing.T) {
	old := `[{"type":"dataset","columns":["artist_mbid"],"data":[{"artist_mbid":"` + simX + `","name":"X","score":3}]}]`
	plain := `[{"artist_mbid":"` + simY + `","name":"Y","score":4}]`
	for _, body := range []string{old, plain, ``, `[]`} {
		rows, err := parseLabs([]byte(body))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if body != `` && body != `[]` && len(rows) != 1 {
			t.Fatalf("%s: rows %v", body, rows)
		}
	}
}

func TestConfig(t *testing.T) {
	env := map[string]string{
		"HOLYARRS_PLUGIN_SETTING_LB_USER":   "listener",
		"HOLYARRS_PLUGIN_SETTING_RANGE":     "yearly",
		"HOLYARRS_PLUGIN_SETTING_SEEDS":     "500",
		"HOLYARRS_PLUGIN_SETTING_IGNORE":    "x " + strings.ToUpper(simX) + ", " + simY,
		"HOLYARRS_PLUGIN_SETTING_ALGORITHM": "bad;value",
	}
	c, problems := loadConfig(func(k string) string { return env[k] })
	if c.Range != "month" || c.Seeds != 25 || c.Algorithm != defaultAlgorithm || !c.Ignore[simX] || !c.Ignore[simY] || len(c.Ignore) != 2 {
		t.Fatalf("config %+v", c)
	}
	if len(problems) != 4 { // range, seeds, token, algorithm
		t.Fatalf("problems %q", problems)
	}
}

// fakeHolyArrs answers the plugin's calls to HolyArrs.
func fakeHolyArrs(t *testing.T, ownedCode int) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer plugin-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case ownedPath:
			if ownedCode != 0 {
				w.WriteHeader(ownedCode)
				return
			}
			fmt.Fprintf(w, `{"items":[{"kind":"artist","id":1,"mbid":"%s","state":"owned"},{"kind":"album","id":1,"mbid":"%s","state":"owned"},{"kind":"movie","id":2,"tmdb":"1","state":"owned"}]}`, strings.ToUpper(owned), simW)
		case neverPath:
			fmt.Fprintf(w, `{"never_add":[{"id":1,"kind":"artist","ids":{"musicbrainz":"%s"},"name":"N"},{"id":2,"kind":"movie","ids":{"tmdb":"5"},"name":"M"}]}`, never)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestHolyArrsArtists(t *testing.T) {
	srv := fakeHolyArrs(t, 0)
	h := newHolyArrs(srv.URL, "plugin-token", log.New(io.Discard, "", 0))
	sets, err := h.artists(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sets.Library) != 1 || !sets.Library[owned] || len(sets.NeverAdd) != 1 || !sets.NeverAdd[never] {
		t.Fatalf("sets %+v", sets)
	}
	srv = fakeHolyArrs(t, http.StatusForbidden)
	h = newHolyArrs(srv.URL, "plugin-token", log.New(io.Discard, "", 0))
	if _, err := h.artists(context.Background()); err == nil || !strings.Contains(err.Error(), "library.read") {
		t.Fatalf("err %v", err)
	}
}

func TestPageLeavesOutWhatIsNowInTheLibrary(t *testing.T) {
	cfg := testConfig()
	cfg.MinSimilar = 0
	r := newRig(t, cfg)
	r.lb.artists = []map[string]any{artist(seedA, "Seed A", 10)}
	r.lb.similar[seedA] = []map[string]any{labs(simX, "X", 10), labs(owned, "Owned", 9), labs(simY, `<b>Y</b>`, 8)}
	if err := r.d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.suggestions()) != 3 {
		t.Fatalf("suggestions %v", r.suggestions())
	}
	srv := fakeHolyArrs(t, 0) // now owns "owned"
	ha := newHolyArrs(srv.URL, "plugin-token", log.New(io.Discard, "", 0))
	r.d.ha = ha
	a := &app{cfg: cfg, d: r.d, ha: ha, st: r.d.st, log: r.d.log, now: func() time.Time { return r.now }}
	ans := a.serve(context.Background(), "index.html")
	if ans.Status != http.StatusOK || !strings.HasPrefix(ans.Type, "text/html") {
		t.Fatalf("answer %d %s", ans.Status, ans.Type)
	}
	body := string(ans.Body)
	if strings.Contains(body, "/*DATA*/null") || strings.Contains(body, owned) || !strings.Contains(body, simX) {
		t.Fatal("page data wrong")
	}
	if strings.Contains(body, "<b>Y</b>") {
		t.Fatal("a name reached the page unescaped")
	}
	if a.serve(context.Background(), "other.js").Status != http.StatusNotFound {
		t.Fatal("unknown file served")
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	st, _ := openStore(path)
	now := time.Now()
	st.putSimilar(seedA, []similar{{MBID: simX, Name: "X", Score: 1, Source: "listenbrainz"}}, now)
	if err := st.save(); err != nil {
		t.Fatal(err)
	}
	st2, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if items, ok := st2.cached(seedA, now); !ok || len(items) != 1 {
		t.Fatalf("cache %v %v", items, ok)
	}
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st3, err := openStore(path); err == nil || st3.d.Similar == nil {
		t.Fatal("a broken file must report and start empty")
	}
}
