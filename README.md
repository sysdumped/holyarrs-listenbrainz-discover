# ListenBrainz Discover for HolyArrs

A [HolyArrs](https://holyarrs.com) plugin that **suggests new artists** from
what you really listen to. It starts from your top artists on
[ListenBrainz](https://listenbrainz.org), finds artists like them and shows
the best ones on a page under **Plugins**, each with its reason, such as
*Like Radiohead, Portishead and Massive Attack*.

It only suggests. It never adds anything to your Library: open an artist from
the page and add it in HolyArrs the usual way, with your own choices of albums.

## How it works

Once a day (you can change how often):

1. It reads your top artists (`/1/stats/user/<you>/artists`), the first 25
   by default, for the period you choose. In ListenBrainz `month`, `quarter`
   and `half_yearly` are the last *whole* calendar periods, so they stay empty
   until one has passed since your first listen. Until then the plugin uses
   `this_month`, then `all_time`, and the page says which one it used.
2. For each one it asks the ListenBrainz Labs API which artists are like it
   (`similar-artists`), with the data set ListenBrainz' own artist explorer
   uses. Everything is matched by **MusicBrainz id**, never by name.
3. If ListenBrainz knows fewer than 5 similar artists for one of them, and you
   set a Last.fm API key, it also asks Last.fm (`artist.getSimilar`, by
   MusicBrainz id first, then by name). Only Last.fm artists that have a
   MusicBrainz id are kept.
4. Each similarity runs from 0 to 1. It is weighted by how much you play that
   artist compared with your most played one, and the weights are added up.
   An artist like several of yours gets a bonus of 25% for each one past the
   first. The page shows the score times 100.
5. It leaves out your own top artists, the artists in your Library, those on
   the Never-add list, those on its own ignore list and those that are
   resting (below).
6. The best ones, 10 by default, go on the page.

Similar artists are kept for 7 days in the plugin's data folder, so a daily
run makes one statistics call and only a few similarity calls.

### Suggestions come and go

There is no *Dismiss* button: a plugin page can't send anything back to the
plugin. Instead a suggestion stays on the page for 14 days. If you don't add
the artist by then, it rests for 90 days before it can come back, sooner
only if its score grows by half. Both numbers are settings. For an artist you
never want to see, put its MusicBrainz id in **Never suggest**. Once an
artist is in your Library it leaves the page at once.

## Needs

- HolyArrs 1.4.0 or newer, on Linux (the Docker image works).
- A ListenBrainz account that gets your listens, for example from Navidrome's
  ListenBrainz scrobbling (in Navidrome: *Personal* → *Scrobble to
  ListenBrainz*). ListenBrainz works out statistics on its own schedule: a
  new account can take a day or more to have them. Until then the plugin
  asks again every 6 hours.
- Optional: a Last.fm API key.

## Set up

1. Copy your user token from [listenbrainz.org/settings](https://listenbrainz.org/settings/).
2. Install the plugin in HolyArrs and approve it.
3. Fill in the settings:

   | Setting | What to put |
   |---|---|
   | ListenBrainz user name | Your user name on listenbrainz.org |
   | ListenBrainz user token | The token from step 1 (stored encrypted). It goes with every call to ListenBrainz |
   | Listening period | `this_month`, `month` (default), `quarter`, `half_yearly`, `this_year` or `all_time`. `month`, `quarter` and `half_yearly` are the last whole ones |
   | Top artists to start from | 1 to 100, default 25 |
   | Most suggestions | 1 to 50, default 10 |
   | Lowest score | 0 to 100, default 10 |
   | Last.fm API key | Optional, from [last.fm/api/account/create](https://www.last.fm/api/account/create) (stored encrypted) |
   | Ask Last.fm below this many | 0 to 50, default 5 |
   | Run every (hours) | 6 to 168, default 24 |
   | Keep a suggestion (days) | 1 to 90, default 14 |
   | Then leave it out (days) | 0 to 3650, default 90 |
   | Never suggest | MusicBrainz artist ids, separated by spaces or commas |
   | Language | `en` or `it`, for the page |
   | ListenBrainz similarity data set | Leave empty. To try another one, give its name as the Labs API lists it |

4. Open **Plugins → ListenBrainz Discover**. The first run starts about 20
   seconds after the plugin starts; open the page again to see its result.

## What it asks for

| | |
|---|---|
| Permissions | `library.read`, to read which artists are in your Library (`/api/v1/titles/owned`) and the Never-add list. `pages.add`, for its page |
| Hosts | `api.listenbrainz.org` (your top artists), `labs.api.listenbrainz.org` (similar artists), `ws.audioscrobbler.com` (Last.fm, only with a key) |
| Folders | None |
| Data folder | `state.json`: similar artists (kept 7 days), the current suggestions and which artists were suggested when, so they can rest |

It does not ask for any permission to change the Library. **Open in
HolyArrs** on the page opens the artist's page in HolyArrs, where you add it
yourself.

## Rate limits

- ListenBrainz: at most four calls a second. The plugin reads the
  `X-RateLimit-Remaining` and `X-RateLimit-Reset-In` headers and waits for
  the window to reset when none are left. A `429` is waited out and tried
  again.
- Last.fm: at most one call a second, and a rate limit answer (error 29) is
  waited out.
- Every call has a 30 second timeout. Network errors and `5xx` answers are
  tried up to four times, waiting 2, 4 and 8 seconds. A failed similarity call
  is not cached, so the next run asks again.
- A run that fails is tried again an hour later. While ListenBrainz has no
  statistics for you, the plugin asks again every 6 hours.

## What it does not do

- It never adds, changes or removes anything in HolyArrs.
- No matching by name: an artist without a MusicBrainz id is left out.
- No other hosts, no telemetry, no code downloaded at run time. The token and
  the key are sent only to ListenBrainz and Last.fm and never written to the
  log.

## Build and test

```sh
go vet ./...
go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -mod=readonly -o build/amd64/plugin .
```

## Licence

MIT
