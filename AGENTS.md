# AGENTS.md

- What lives here: shared libraries that are not base plumbing (integrations with the outside: mcpserver, llmwire,
  webfetch, applemusic, analytics, notify, geofeed, fal, tavily). Base functionality goes to ship's kit; a library for
  one app stays in that app. User: kit "is more about common base functionality"; a repo per library "is totally
  overblown". llmwire and webfetch were own repos (archived after the move); their rules are their dir's AGENTS.md.
- One module, one version line, a package per library. No nested go.mod: every new module costs release wiring.
  A library's dependencies land in every consumer's module graph (go.sum lines, not builds): keep them few, pure Go.
- Consumers are the trick77 apps; a v0.x minor may break them. Breaking change = minor, say so in the release note.
- applemusic: one Client, two policies. loom's tunewire answers a user (Tries 1, RateLimitWait 5 s); reworm's import
  is a batch (Tries 4, no 429 wait: Apple's 429 window lasted ~3.5 h on 2026-11-04, retrying only prolongs it).
  Keep both callers' behavior when changing get.
- mcpserver: protocol only. App concepts stay in the app (loom's X-Loom-User is loom's `internal/loomuser`, named via
  `Server.UserHeader`; peeq's channel hint rides `InstructionsFunc`/`DescriptionFunc`).
- analytics: named after the `ANALYTICS_*` settings it reads, never after the product (user: no import may change with
  a product's name). The contract is trick77/trakk's INTEGRATION.md; `Event` carries exactly its fields, never more (raw
  headers carry cookies and credentials). Consumers: ipverse lens, lens-console, lens-gateway, ismimodown.
  A 404 is retried: Traefik answers it while the collector's container is recreated, and each deploy of it lost every
  app's batches. Another 4xx drops the batch: kept, one a firewall refuses for its probe paths blocks the feed. `maxAge` < 1 h: Trakk files an event over an hour old at
  the receive time.
- cron: lifted from loom's `internal/schedule`; loom still runs its own copy until it switches. Consumer: flow. The
  floor between runs is the caller's (loom 12 h as a cost brake, flow 1 h). No outside system behind it: here and
  not in kit because it is a feature two apps share, not base plumbing.
- fal, tavily: lifted from loom's image and search sidecars (`internal/imagegen`, `cmd/loom-search`); loom still runs
  its own copies until it switches. Second consumer: jamsession. Keys are passed in, never read from the environment.
  fal reports no price per request: `fal/price.go` holds fal's published rates and goes stale unseen when they change.
- geofeed: ported from ipverse core, whose `internal/geofeed` now builds on it. ErrEmpty makes lens delete a feed, so it needs proof (no data line at all): servers send block pages, JSON errors and
  text naming the client's address as 200. No 429 retry: the caller comes back a day later. Never import webfetch: it
  pulls goquery and x/net/html into the consumer's binary.
- notify: shoutrrr is the nicholas-fedor fork, not containrrr (owner's call, an exception to the 1k-star rule).
  Six services only (owner): most are never needed, and each is build weight in every app
  that notifies. Never import shoutrrr's router, not even from a test: it imports every service, MQTT (paho,
  gorilla/websocket with GO-2026-6278) and XMPP (mellium) into go.mod and go.sum. Nor a service whose fork tests
  import it (pushbullet's did): go.sum then lists them all again.

## Git & CI

- Gate: `ship check` (`ship` is the `ship()` from ship's README).
- Fresh clone: `make hooks` before the first push (no Makefile: `go run github.com/trick77/ship@master hooks`; check, conform and init install it too); without the pre-push hook a push skips the gate.
- Release by hand (`gh workflow run Release -f bump=auto`), except an auto-merged Dependabot go.mod/go.sum bump:
  that one releases itself (ship.yaml `dependabot.release`; a push trigger misses it, a GITHUB_TOKEN merge starts no
  push run: #36 sat unreleased for five days). Merged by hand (a major) → release by hand, else the next auto-merged
  bump takes it along. User: dependabot "auto-releases", the rest stays manual.
  A Dependabot release also ships whatever was merged since the last tag, at the bump its `Release:` lines ask for.
- Commit subjects + PR titles: Go style `area: what` (`mcpserver: …`, `llmwire: …`, `webfetch: …`), gated by ship; release notes list them by area.
