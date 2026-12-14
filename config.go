package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// defaultAlgorithm is the similar-artists data set ListenBrainz' own artist
// similarity explorer uses (listenbrainz/webserver/views/explore.py).
const defaultAlgorithm = "session_based_days_7500_session_300_contribution_5_threshold_10_limit_100_filter_True_skip_30"

// ranges are the ListenBrainz statistics ranges offered. month, quarter and
// half_yearly are the last whole calendar periods (data/stats_range.py), so
// they stay empty until one has passed; the this_ ranges run up to today.
var ranges = []string{"this_month", "month", "quarter", "half_yearly", "this_year", "all_time"}

// fallbackRanges are tried, in order, when the chosen range has no statistics.
var fallbackRanges = []string{"this_month", "all_time"}

var (
	userRe      = regexp.MustCompile(`^[A-Za-z0-9_.\- ]{1,64}$`)
	algorithmRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,200}$`)
	mbidRe      = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
)

type config struct {
	User        string        // ListenBrainz user name
	Token       string        // ListenBrainz user token
	Range       string        // statistics range
	Seeds       int           // top artists used as seeds
	Suggestions int           // most suggestions on the page
	MinScore    int           // least score, 0-100
	MinSimilar  int           // fewer similar artists than this asks Last.fm
	LastFMKey   string        // optional Last.fm API key
	Every       time.Duration // time between two runs
	KeepDays    int           // days a suggestion stays on the page
	RestDays    int           // days an expired suggestion stays away
	Ignore      map[string]bool
	Algorithm   string
	Language    string
}

// loadConfig reads the settings. Bad values fall back to the default and are
// reported, so the plugin still starts and the owner sees why in the log.
func loadConfig(getenv func(string) string) (config, []string) {
	var problems []string
	get := func(key string) string { return strings.TrimSpace(getenv("HOLYARRS_PLUGIN_SETTING_" + key)) }
	num := func(key string, def, lo, hi int) int {
		v := get(key)
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < lo || n > hi {
			problems = append(problems, fmt.Sprintf("setting %s must be a whole number from %d to %d; using %d", strings.ToLower(key), lo, hi, def))
			return def
		}
		return n
	}
	pick := func(key string, opts []string, def string) string {
		v := strings.ToLower(get(key))
		if v == "" {
			return def
		}
		for _, o := range opts {
			if v == o {
				return v
			}
		}
		problems = append(problems, fmt.Sprintf("setting %s must be one of %s; using %s", strings.ToLower(key), strings.Join(opts, ", "), def))
		return def
	}

	c := config{
		User:        get("LB_USER"),
		Token:       get("LB_TOKEN"),
		Range:       pick("RANGE", ranges, "month"),
		Seeds:       num("SEEDS", 25, 1, 100),
		Suggestions: num("SUGGESTIONS", 10, 1, 50),
		MinScore:    num("MIN_SCORE", 10, 0, 100),
		MinSimilar:  num("MIN_SIMILAR", 5, 0, 50),
		LastFMKey:   get("LASTFM_KEY"),
		Every:       time.Duration(num("EVERY", 24, 6, 168)) * time.Hour,
		KeepDays:    num("KEEP_DAYS", 14, 1, 90),
		RestDays:    num("REST_DAYS", 90, 0, 3650),
		Ignore:      map[string]bool{},
		Algorithm:   get("ALGORITHM"),
		Language:    pick("LANGUAGE", []string{"en", "it"}, "en"),
	}
	if c.User == "" {
		problems = append(problems, "setting lb_user is empty; fill in your ListenBrainz user name")
	} else if !userRe.MatchString(c.User) {
		problems = append(problems, "setting lb_user does not look like a ListenBrainz user name")
		c.User = ""
	}
	if c.Token == "" {
		problems = append(problems, "setting lb_token is empty; ListenBrainz may refuse calls without your user token (listenbrainz.org/settings)")
	}
	if c.Algorithm == "" {
		c.Algorithm = defaultAlgorithm
	} else if !algorithmRe.MatchString(c.Algorithm) {
		problems = append(problems, "setting algorithm may hold only letters, digits and _; using the default")
		c.Algorithm = defaultAlgorithm
	}
	for _, m := range mbidRe.FindAllString(get("IGNORE"), -1) {
		c.Ignore[strings.ToLower(m)] = true
	}
	return c, problems
}

// validMBID says whether s is a MusicBrainz id.
func validMBID(s string) bool { return len(s) == 36 && mbidRe.MatchString(s) }
