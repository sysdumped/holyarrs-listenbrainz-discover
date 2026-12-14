// Command holyarrs-listenbrainz-discover is a HolyArrs plugin that suggests
// new artists from what you really listen to.
//
// Once a day it reads your top artists from ListenBrainz, asks the
// ListenBrainz Labs API (and, when it finds too few and a key is set,
// Last.fm) which artists are like each one, adds the similarities up weighted
// by how much you play each seed, leaves out what HolyArrs already has or
// must never add, and shows the best ones on a page under Plugins. Everything
// is matched by MusicBrainz id, never by name. It only suggests: it never
// adds anything to the Library.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	_ "time/tzdata" // the sandbox can't read the system's time zones; TZ still applies
)

// version is set at build time with -ldflags "-X main.version=1.0.0".
var version = "dev"

const (
	envTarget = "HOLYARRS_PLUGIN_TARGET"
	envToken  = "HOLYARRS_PLUGIN_TOKEN"
	envData   = "HOLYARRS_PLUGIN_DATA"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	l := log.New(os.Stderr, "", 0)

	cfg, problems := loadConfig(os.Getenv)
	for _, p := range problems {
		l.Print(p)
	}
	// The secrets are read; keep them out of anything started later.
	os.Unsetenv("HOLYARRS_PLUGIN_SETTING_LB_TOKEN")
	os.Unsetenv("HOLYARRS_PLUGIN_SETTING_LASTFM_KEY")
	target, token := os.Getenv(envTarget), os.Getenv(envToken)
	os.Unsetenv(envToken)
	if target == "" || token == "" {
		// Without them there is no page to serve. Wait to be stopped rather
		// than exit, which would turn the plugin off.
		l.Printf("%s or %s is not set; HolyArrs 1.4.0 or newer is needed", envTarget, envToken)
		<-ctx.Done()
		return
	}
	data := os.Getenv(envData)
	if data == "" {
		data = "."
	}
	st, err := openStore(filepath.Join(data, "state.json"))
	if err != nil {
		l.Printf("saved state could not be read, starting empty: %v", err)
	}

	// The outside services go through the plugin's proxy, which Go's
	// net/http finds in HTTPS_PROXY.
	out := &http.Client{Timeout: 30 * time.Second}
	ha := newHolyArrs(target, token, l)
	d := &discoverer{cfg: cfg, lb: newListenBrainz(lbAPI, lbLabs, cfg.Token, out), ha: ha, st: st, log: l, now: time.Now}
	if cfg.LastFMKey != "" {
		d.lf = newLastFM(lastFMAPI, cfg.LastFMKey, out)
	}
	l.Printf("holyarrs-listenbrainz-discover %s started", version)
	a := &app{cfg: cfg, d: d, ha: ha, st: st, log: l, now: time.Now}
	a.run(ctx)
	if err := st.save(); err != nil {
		l.Printf("state could not be saved: %v", err)
	}
	l.Print("stopped")
}
