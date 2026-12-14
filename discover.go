package main

import (
	"context"
	"errors"
	"log"
	"math"
	"sort"
	"strings"
	"time"
)

const (
	// seedBonus raises an artist's score by this share for each seed past
	// the first that it is like.
	seedBonus = 0.25
	// comeBack is how much a resting artist's score must grow to return early.
	comeBack = 1.5
	// becauseMost is how many seed names a suggestion gives as its reason.
	becauseMost = 5
)

// library is what HolyArrs tells the plugin about artists.
type library interface {
	artists(ctx context.Context) (artistSets, error)
}

// discoverer turns listening statistics into suggestions.
type discoverer struct {
	cfg config
	lb  *listenBrainz
	lf  *lastFM // nil without a Last.fm key
	ha  library
	st  *store
	log *log.Logger
	now func() time.Time
}

// candidate is an artist found while scoring.
type candidate struct {
	mbid    string
	name    string
	raw     float64
	from    map[string]float64 // seed name to what it added
	sources map[string]bool
}

// run makes a new list of suggestions. A run that can't read the statistics
// keeps the list it had.
func (d *discoverer) run(ctx context.Context) error {
	now := d.now()
	info := runInfo{At: now}
	lbBefore, lfBefore := d.lb.g.count(), 0
	if d.lf != nil {
		lfBefore = d.lf.g.count()
	}
	defer func() {
		info.LBCalls = d.lb.g.count() - lbBefore
		if d.lf != nil {
			info.LastFM = d.lf.g.count() - lfBefore
		}
		d.st.mu.Lock()
		d.st.d.Run = info
		d.st.mu.Unlock()
		d.st.prune(now, d.cfg.RestDays)
	}()

	if d.cfg.User == "" {
		info.Note = "no ListenBrainz user name set"
		return errors.New("setting lb_user is empty")
	}
	seeds, rng, err := d.topArtists(ctx)
	if errors.Is(err, errNoStats) {
		info.OK, info.Note = true, "ListenBrainz has no statistics for you yet; the list was kept"
		return errWaitStats
	}
	info.Range = rng
	if err != nil {
		info.Note = err.Error()
		return err
	}
	sets, err := d.ha.artists(ctx)
	if err != nil {
		info.Note = err.Error()
		return err
	}

	cands, used := d.score(ctx, seeds, &info)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	exclude := map[string]bool{}
	for _, s := range seeds {
		if s.MBID != "" {
			exclude[s.MBID] = true
		}
	}
	for m := range sets.Library {
		exclude[m] = true
	}
	for m := range sets.NeverAdd {
		exclude[m] = true
	}
	for m := range d.cfg.Ignore {
		exclude[m] = true
	}
	list := make([]*candidate, 0, len(cands))
	for _, c := range cands {
		if exclude[c.mbid] {
			info.Excluded++
			continue
		}
		if points(c.raw) < d.cfg.MinScore {
			continue
		}
		list = append(list, c)
	}
	info.Candidates = len(list)
	sort.Slice(list, func(i, j int) bool {
		if list[i].raw != list[j].raw {
			return list[i].raw > list[j].raw
		}
		return list[i].mbid < list[j].mbid
	})

	d.st.mu.Lock()
	defer d.st.mu.Unlock()
	d.st.d.Suggestions = d.pick(list, now)
	d.st.d.Seeds = used
	info.Seeds = len(used)
	info.OK = true
	return nil
}

// errWaitStats says no range has statistics yet: not a failure, but worth
// asking again sooner than the usual run.
var errWaitStats = errors.New("waiting for ListenBrainz statistics")

// topArtists reads the chosen range, or the first fallback that has
// statistics, and says which range it used.
func (d *discoverer) topArtists(ctx context.Context) ([]seed, string, error) {
	try := []string{d.cfg.Range}
	for _, r := range fallbackRanges {
		if r != d.cfg.Range {
			try = append(try, r)
		}
	}
	for _, rng := range try {
		seeds, err := d.lb.topArtists(ctx, d.cfg.User, rng, d.cfg.Seeds)
		if errors.Is(err, errNoStats) {
			continue
		}
		if err == nil && rng != d.cfg.Range {
			d.log.Printf("ListenBrainz has no %s statistics yet; using %s", d.cfg.Range, rng)
		}
		return seeds, rng, err
	}
	return nil, "", errNoStats
}

// score asks for the artists like each seed, from the cache when fresh, and
// adds them up: each similarity (0 to 1) is weighted by how much the seed is
// played compared with the most played one.
func (d *discoverer) score(ctx context.Context, seeds []seed, info *runInfo) (map[string]*candidate, []seedView) {
	most := 0
	for _, s := range seeds {
		most = max(most, s.Listens)
	}
	cands := map[string]*candidate{}
	var used []seedView
	noMBID, lfOff := 0, d.lf == nil
	for _, s := range seeds {
		used = append(used, seedView{MBID: s.MBID, Name: s.Name, Listens: s.Listens})
		if s.MBID == "" {
			noMBID++
			continue
		}
		if ctx.Err() != nil {
			return nil, nil
		}
		items, ok := d.st.cached(s.MBID, d.now())
		if ok {
			info.Cached++
		} else {
			var lbErr error
			items, lbErr = d.lb.similarArtists(ctx, s.MBID, d.cfg.Algorithm)
			if lbErr != nil {
				d.log.Printf("%s: %v", s.Name, lbErr)
			}
			if len(items) < d.cfg.MinSimilar && !lfOff {
				more, err := d.lf.similarArtists(ctx, s.MBID, s.Name)
				switch {
				case errors.Is(err, errLastFMKey):
					d.log.Print(err)
					lfOff = true
				case err != nil:
					d.log.Printf("%s: %v", s.Name, err)
				}
				items = merge(items, more)
			}
			// A failed call is asked again next run, not cached empty.
			if lbErr == nil && ctx.Err() == nil {
				d.st.putSimilar(s.MBID, items, d.now())
			}
		}
		weight := 1.0
		if most > 0 {
			weight = float64(s.Listens) / float64(most)
		}
		for _, it := range items {
			c := cands[it.MBID]
			if c == nil {
				c = &candidate{mbid: it.MBID, name: it.Name, from: map[string]float64{}, sources: map[string]bool{}}
				cands[it.MBID] = c
			}
			if c.name == "" {
				c.name = it.Name
			}
			add := it.Score * weight
			c.raw += add
			c.from[seedName(s)] += add
			c.sources[it.Source] = true
		}
	}
	for _, c := range cands {
		if n := len(c.from); n > 1 {
			c.raw *= 1 + seedBonus*float64(n-1)
		}
	}
	if noMBID > 0 {
		d.log.Printf("%d top artists have no MusicBrainz id in ListenBrainz and were left out", noMBID)
	}
	return cands, used
}

// pick takes the best candidates that are not resting. A suggestion stays
// KeepDays on the page; then it rests RestDays, unless its score grows by half.
// The caller holds the store lock.
func (d *discoverer) pick(list []*candidate, now time.Time) []suggestion {
	keep := time.Duration(d.cfg.KeepDays) * 24 * time.Hour
	rest := time.Duration(d.cfg.RestDays) * 24 * time.Hour
	shownMap := d.st.d.Shown
	var out []suggestion
	for _, c := range list {
		if len(out) >= d.cfg.Suggestions {
			break
		}
		sh := shownMap[c.mbid]
		if sh != nil && !sh.RestUntil.IsZero() {
			if now.Before(sh.RestUntil) && c.raw < comeBack*sh.Score {
				continue // resting
			}
			sh = nil // rest over, or it grew enough to return
		}
		if sh != nil && now.Sub(sh.Last) > keep {
			sh = nil // off the page long enough to start again
		}
		if sh == nil {
			sh = &shown{First: now}
			shownMap[c.mbid] = sh
		}
		sh.Name = c.name
		if now.Sub(sh.First) >= keep {
			sh.RestUntil, sh.Score = now.Add(rest), c.raw
			continue
		}
		sh.Last, sh.Score = now, c.raw
		out = append(out, suggestion{
			MBID: c.mbid, Name: c.name, Score: points(c.raw), Raw: c.raw,
			Because: because(c.from), Seeds: len(c.from), Sources: keys(c.sources),
			First: sh.First, Expires: sh.First.Add(keep),
		})
	}
	return out
}

// merge adds Last.fm artists that ListenBrainz did not give.
func merge(a, b []similar) []similar {
	seen := map[string]bool{}
	for _, x := range a {
		seen[x.MBID] = true
	}
	for _, x := range b {
		if !seen[x.MBID] {
			seen[x.MBID] = true
			a = append(a, x)
		}
	}
	return a
}

func because(from map[string]float64) []string {
	names := keys(from)
	sort.SliceStable(names, func(i, j int) bool { return from[names[i]] > from[names[j]] })
	if len(names) > becauseMost {
		names = names[:becauseMost]
	}
	return names
}

func keys[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func seedName(s seed) string {
	if n := strings.TrimSpace(s.Name); n != "" {
		return n
	}
	return s.MBID
}

// points is the score as shown: the raw score times 100, rounded.
func points(raw float64) int { return int(math.Round(raw * 100)) }
