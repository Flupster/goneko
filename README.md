# goneko

[![CI](https://github.com/Flupster/goneko/actions/workflows/ci.yml/badge.svg)](https://github.com/Flupster/goneko/actions/workflows/ci.yml)

Go bot that watches [nyaa.si](https://nyaa.si) and announces new releases on
IRC (Rizon `#nyaannounce`) in a format [autobrr](https://autobrr.com) can
parse. It keeps every release it has seen in MongoDB, so nothing is announced
twice.

```
[Anime - English-translated] - [Group] Show - 09 [1080p] - (1.40GiB) - https://nyaa.si/view/2192600/torrent trusted
```

## Features

- **Polite scraping.** One request to the nyaa.si front page every 30
  seconds, never faster (nyaa bans clients that request too often).
- **autobrr-compatible announcements.** Every line is checked against
  autobrr's own [nyaa pattern](https://github.com/autobrr/autobrr/blob/develop/internal/indexer/definitions/nyaa.yaml)
  before it's sent, so autobrr users can filter on category, release name,
  size and trusted/remake/batch tags.
- **No channel floods.** If the database is ever empty (first run, or Mongo
  lost its data), that page is stored without being announced instead of
  posting ~75 lines at once. Announcements are limited to one per second.
- **Keeps its nick.** If its nick is taken (a ghost after a reconnect, or
  someone else), it gets it back through Rizon's NickServ
  (`RECOVER`/`RELEASE`/`IDENTIFY`) and asks ChanServ for its voice again.
- **Doesn't lose announcements.** While it's disconnected from IRC,
  announcements wait and go out once it reconnects. On shutdown it spends up
  to 5 seconds sending what's still queued before it quits.
- **#subsplease mirror.** Trusted SubsPlease releases also go to
  `#subsplease`.
- **Stays in its channels.** It joins `#nyaannounce` and `#subsplease` on
  connect and keeps checking: after a kick it rejoins (waiting longer if
  kicks keep coming), and any channel it's missing gets rejoined within 30
  seconds.
- **Health checks.** It warns in the log when scraping keeps failing (or
  nyaa's page stops parsing), IRC stays down, or Mongo stops answering, and
  the Docker container turns unhealthy (see [Health](#health)).
- **Prometheus metrics** at `/metrics`: scraping, new releases, how fast
  they're picked up, IRC delivery, Mongo latency and health (see
  [Metrics](#metrics)).
- **Single static binary**, or Docker.

## Running it

### Release binaries

Download the binary for your platform from
[Releases](https://github.com/Flupster/goneko/releases) (e.g.
`goneko_linux_amd64`; `SHA256SUMS` lists the checksums) and run it. The
binaries are static and carry their own CA certificates, so they also work on
minimal images (`debian:*-slim`, `scratch`).

### Docker

Release images are on the GitHub Container Registry for linux/amd64 and
linux/arm64:

```sh
docker pull ghcr.io/flupster/goneko:latest
```

Or build and run it with MongoDB from this repository:

```sh
cp .env.example .env   # then fill it in (see Configuration)
docker compose up -d --build
```

`IRC_HOST` must be reachable from inside the container (e.g. your ZNC
bouncer), not `127.0.0.1`.

### From source

```sh
scripts/build.sh                 # Linux, macOS and Windows binaries in dist/
./dist/goneko_linux_amd64
```

### Flags

- `--debug`: verbose logging, including every IRC line in and out
  (passwords masked)
- `--api-addr`: HTTP address for `/api/health` and `/metrics`, default
  `:9050`; empty disables both (and with them the Docker healthcheck)
- `--version`: print the version (it's also logged on startup)
- `--healthcheck`: ask the running bot's `/api/health` (at `--api-addr`)
  whether it's healthy; exits 0 if so. The Docker image's `HEALTHCHECK` uses
  it

## Configuration

Read from environment variables or a `.env` file in the working directory
(real environment variables win). See [`.env.example`](.env.example).

| Variable | Required | Description |
|---|---|---|
| `MONGO_CONNECT` | yes | MongoDB connection string |
| `IRC_HOST`, `IRC_PORT` | yes | IRC server, or your ZNC bouncer |
| `IRC_NICK` | yes | The bot's nick |
| `IRC_PASSWORD` | | Server password (e.g. your ZNC login, `user:pass`) |
| `IRC_NICKSERV_PASSWORD` | | NickServ password, used to identify and recover the nick |
| `IRC_TLS` | | `true` to connect over TLS (default `false`); see [TLS](#tls) |
| `IRC_TLS_FINGERPRINT` | | With `IRC_TLS`: trust the server's certificate by its SHA-256 fingerprint instead of a CA (for ZNC's self-signed certificate) |
| `IRC_CHANNEL` | | Announcement channel, default `#nyaannounce`. The bot also stays in `#subsplease` |
| `ANNOUNCE_ON_EMPTY_DB` | | `true` to announce everything even when the database is empty (default `false`) |
| `MONGO_USER`, `MONGO_PASSWORD` | | Credentials for the Mongo container in `docker-compose.yml`; set your own |

### TLS

Without `IRC_TLS`, the connection is plain TCP, so `IRC_PASSWORD` (your ZNC
login) and the NickServ password cross the network unencrypted. The bot
warns about this at startup when `IRC_HOST` is another machine.

Set `IRC_TLS=true` and point `IRC_PORT` at a TLS port (an SSL listener in
ZNC, or 6697 on Rizon). The certificate is checked against the system's
CAs. ZNC's own certificate is usually self-signed, so pin it instead:

```sh
openssl s_client -connect znc.example.com:6697 </dev/null 2>/dev/null \
  | openssl x509 -noout -fingerprint -sha256
```

and set `IRC_TLS_FINGERPRINT` to what it prints (`sha256 Fingerprint=AB:CD:...`,
or just the hex).
Only a server with exactly that certificate is accepted, and nothing is sent
to any other.

## Health

Every 30 seconds the bot checks:

| Check | Fails when |
|---|---|
| `scrape` | No successful scrape for 5 minutes (a nyaa page with no releases counts as a failure: it's blocked, or the layout changed) |
| `irc` | Disconnected from IRC for 3 minutes |
| `mongo` | MongoDB doesn't answer a ping |

A check that starts failing is logged as a warning (`"health check failing"`,
with the reason), and again at info when it recovers. `GET /api/health` returns
the latest result:

```json
{"healthy":false,"checked":"2026-12-04T05:33:48Z","checks":{"irc":{"ok":true},"mongo":{"ok":false,"error":"server selection error: ..."},"scrape":{"ok":true}}}
```

The Docker image's `HEALTHCHECK` runs `goneko --healthcheck` every 30
seconds, so `docker ps` shows the container as unhealthy after three failed
checks in a row. It assumes the default `--api-addr` (`:9050`); if you change
that, override the healthcheck too. Docker doesn't restart unhealthy
containers by itself: point your monitoring (or something like autoheal) at
it.

## Metrics

`GET /metrics` serves Prometheus metrics on the same address as
`/api/health`. Point Prometheus at it:

```yaml
scrape_configs:
  - job_name: goneko
    static_configs:
      - targets: ["localhost:9050"]
```

| Metric | Type | What it tracks |
|---|---|---|
| `goneko_build_info{version,goversion}` | gauge | Always 1; the running version |
| `goneko_scrapes_total{result}` | counter | Scrapes by result: `ok`, `error`, `empty` (blocked, or the layout changed) |
| `goneko_scrape_duration_seconds` | histogram | Fetching and parsing the nyaa page, failed scrapes included |
| `goneko_last_successful_scrape_timestamp_seconds` | gauge | When the last good scrape happened |
| `goneko_scrape_releases` | gauge | Releases on the page in the last good scrape (normally 75) |
| `goneko_nyaa_responses_total{code}` | counter | nyaa responses by HTTP status (`error` when there was no response) |
| `goneko_releases_new_total{category,kind}` | counter | New releases by nyaa category and kind (`trusted`, `remake`, `batch`, `normal`); not the first page saved into an empty database |
| `goneko_release_detect_delay_seconds` | histogram | From a release's publish time on nyaa to goneko seeing it |
| `goneko_scrape_pages_all_new_total` | counter | Scrapes where every release was new, so some in between were probably missed |
| `goneko_releases_stored` | gauge | Releases in MongoDB: counted at startup, then +1 per new release |
| `goneko_announcements_rejected_total` | counter | Releases not announced because the line wouldn't match autobrr's pattern |
| `goneko_announcements_misparsed_total` | counter | Announcements sent that autobrr will split wrongly |
| `goneko_irc_connected` | gauge | 1 while connected to IRC |
| `goneko_irc_connects_total`, `goneko_irc_disconnects_total` | counter | Connections made and lost |
| `goneko_irc_messages_sent_total{target}` | counter | Messages sent, by channel |
| `goneko_irc_messages_dropped_total{reason}` | counter | Messages never sent: `queue_full`, `send_error`, `shutdown` |
| `goneko_irc_queue_length` | gauge | Messages waiting to be sent |
| `goneko_irc_send_delay_seconds` | histogram | Time from queueing a message to sending it (rate limit, reconnects) |
| `goneko_irc_channel_joined{channel}` | gauge | 1 while the bot is in the channel |
| `goneko_irc_channel_users{channel}` | gauge | Users in the channel, checked on join and every 5 minutes (also logged as `"channel size"`) |
| `goneko_irc_kicks_total{channel}` | counter | Kicks |
| `goneko_irc_refused_total{code}` | counter | Messages, joins or LISTs the server refused, by numeric (`263`: LIST refused while the server was busy) |
| `goneko_irc_nick_recoveries_total{result}` | counter | Nick recovery attempts: `ok`, `failed` |
| `goneko_mongo_operation_duration_seconds{op}` | histogram | MongoDB latency by operation |
| `goneko_mongo_errors_total{op}` | counter | Failed MongoDB operations |
| `goneko_healthy` | gauge | 1 when every health check passes (what `/api/health` reports) |
| `goneko_health_check_ok{check}` | gauge | Each health check: `scrape`, `irc`, `mongo` |

The standard Go runtime (`go_*`) and process (`process_*`) metrics are
served too.

Some useful queries:

```promql
# New releases per hour
sum(increase(goneko_releases_new_total[1h]))
# 95th percentile of how long after publishing a release is seen
histogram_quantile(0.95, sum by (le) (rate(goneko_release_detect_delay_seconds_bucket[1h])))
# Share of scrapes failing
sum(rate(goneko_scrapes_total{result!="ok"}[15m])) / sum(rate(goneko_scrapes_total[15m]))
# Audience growth over a week
delta(goneko_irc_channel_users[7d])
# Announcements lost
sum(increase(goneko_irc_messages_dropped_total[1d]))
```

## Development

`docker-compose.dev.yml` runs a throwaway local IRC network that behaves like
Rizon: Rizon's own IRC server ([plexus4](https://gitlab.com/rizon/plexus4))
with [Anope](https://github.com/anope/anope) services, plus MongoDB and the
bot. Nothing is kept between runs, and a seed step registers the bot's nick
and channel on every start. Details, and how close it is to Rizon, are in
[`dev/irc/README.md`](dev/irc/README.md).

```sh
scripts/dev-test.sh            # fresh dev network, all tests, then start the bot
scripts/dev-test.sh --no-app   # tests only
scripts/dev-test.sh --down     # stop and remove the dev containers
```

Watch it with any IRC client on `127.0.0.1:6667` in `#nyaannounce`.

### Tests

```sh
go test ./...
```

runs the unit tests. With the dev network up, the integration tests run too:

```sh
IRC_TEST_ADDR=127.0.0.1:6667 \
MONGO_TEST_URI="mongodb://neko:neko@localhost:27017/neko_test?authSource=admin" \
go test -count=1 ./...
```

They connect to the local network as their own nicks, so you can watch them
in `#nyaannounce`. A few parser tests use a real copy of the nyaa.si front
page, which isn't committed: `scripts/dev-test.sh` downloads it once to
`/tmp/goneko/` (without it, those tests are skipped). VS Code is set up to
run all of this from its Testing panel (`.vscode/settings.json`).

## Releasing

Push a version tag and GitHub Actions does the rest:

```sh
git tag v1.2.3
git push origin v1.2.3
```

The tag has to be on `main`; a tag anywhere else fails the release. GitHub
Actions builds the binaries into a draft GitHub Release (GoReleaser, see
[`.goreleaser.yaml`](.goreleaser.yaml)) and pushes the Docker image tagged
`1.2.3`, `1.2` and `latest`, then publishes the release once both are done.
If a step fails, the release stays a draft: fix it and re-run the workflow.

Pre-release tags like `v1.3.0-rc1` are marked as pre-releases on GitHub, and
their image is tagged only `1.3.0-rc1`, so `latest` and `1.3` don't move.

## Contributing

`main` is protected: changes go in through pull requests, and CI (lint, unit
tests, integration tests on the dev network, Docker build) has to pass before
they can be merged.

## Project layout

```
main.go                 startup, config, scrape loop
internal/nyaa           nyaa.si scraper and HTML parser
internal/store          MongoDB storage
internal/announce       announcement format, IRC client, nick recovery
internal/api            HTTP server (/api/health, /metrics)
internal/metrics        Prometheus metrics
dev/irc                 local Rizon-like IRC network for development
scripts/                dev-test.sh, build.sh
.github/workflows       CI and releases
```
