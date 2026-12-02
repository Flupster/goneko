# Local Rizon-like IRC network

A dev-only IRC network for testing the bot's announcements and NickServ nick
recovery without touching Rizon.

| Piece | What | Source |
|---|---|---|
| `plexus` | Rizon's own IRC server, plexus4 | [gitlab.com/rizon/plexus4](https://gitlab.com/rizon/plexus4) @ `9eeef87` (2026-04-15) |
| `anope` | Anope IRC services: NickServ, ChanServ, … | [github.com/anope/anope](https://github.com/anope/anope) 2.1.27 |

They live in `docker-compose.dev.yml` (with a Mongo for the bot), separate
from the production `docker-compose.yml`. Both are built from source (the
first build takes a few minutes).

## Test and run in one go

```sh
scripts/dev-test.sh            # fresh network, all tests, then start the dev bot
scripts/dev-test.sh --no-app   # same, but don't start the bot
scripts/dev-test.sh --down     # stop and remove all the dev containers
```

It stops any running dev bot, rebuilds and recreates the network (so it
starts empty), waits for the seed, runs `go test ./...` with the live IRC and
Mongo tests switched on, and only starts the bot if everything passes. On a
failure it leaves the network up so you can look around.

The parser tests also need a real nyaa.si front page. It isn't committed:
the script downloads it to `/tmp/goneko/nyaa-index.html` the first time
(one request, after a 30s pause if it just stopped a bot that was scraping)
and reuses it after that. Delete the file to fetch a fresh copy. Without it,
`go test` skips just those tests.

## Running it

```sh
docker compose -f docker-compose.dev.yml up -d --build
```

- This also starts the bot (`app`) as `NekoNeko` with `--debug`, all
  settings hard-coded in the compose file.
- HexChat: `127.0.0.1:6667`, no TLS, no server password.
- To run the bot with `go run .` instead, leave the app out:
  `docker compose -f docker-compose.dev.yml up -d --build mongo plexus anope seed`
  (with `.env` at `IRC_HOST="127.0.0.1"`, `IRC_PORT="6667"`). Never both:
  they'd fight over `NekoNeko` and double the nyaa request rate.
- `NekoNeko`'s NickServ password here is `nekoneko-dev-only` (dev only).
- Logs: `docker compose -f docker-compose.dev.yml logs -f anope` shows every NickServ/ChanServ action.
- IRC operator: `/OPER admin admin`.

Nothing is kept. Mongo and Anope store their data in memory (`tmpfs`), so
every time their containers stop, the releases, nicks and channels are gone.
On each start the `seed` service (`seed/seed.py`) sets things up the way
they are on Rizon, before the bot starts:

- `NekoNeko` registered with NickServ, password `nekoneko-dev-only`. If
  someone already has the nick, the seed renames them first (OperServ
  `SVSNICK`); a running bot gets it back with `RECOVER`.
- `#nyaannounce` registered (founder `NekoAdmin`, a dev services root) with
  `NekoNeko` on its VOP list, so the bot is auto-voiced.

Your own HexChat nick isn't registered after a restart; register it again
with `/msg NickServ REGISTER <password>` if you want it.

To start from scratch without stopping everything, recreate the stateful
containers: `docker compose -f docker-compose.dev.yml up -d --force-recreate mongo anope seed`.

## Testing nick recovery

1. `NekoNeko` is already registered by the seed (`nekoneko-dev-only`).
2. Stop the bot. In HexChat, `/nick NekoNeko` (don't identify).
3. Start the bot. It connects as `NekoNeko_0`, and within 10 seconds sends
   `RECOVER`. NickServ renames you to `GuestNNNN` and moves the bot onto
   `NekoNeko` (log line: `nick recovered`).

## Live tests you can watch

The IRC client has tests that run against this network in `#nyaannounce`. Join
the channel in HexChat, then:

```sh
IRC_TEST_ADDR=127.0.0.1:6667 go test -count=1 -v -run Live ./internal/announce
```

- `TestLive_Announcements`: `NekoLive` posts three `[live test]` releases,
  one per second.
- `TestLive_NickRecovery`: a client grabs `NekoTest` without identifying; the
  bot connects as `NekoTest_0`, `RECOVER`s it (the thief becomes `GuestNNNN`)
  and says so in the channel.
- `TestLive_RejoinsAfterKick`: `NekoKeep` joins `#nyaannounce` and
  `#subsplease`, the channel founder `NekoAdmin` kicks it through ChanServ,
  and it rejoins a couple of seconds later.

They use their own nicks, so they don't disturb a bot already running as
`NekoNeko`. Without `IRC_TEST_ADDR` they're skipped.

From VS Code's Testing panel they run too: `.vscode/settings.json` sets
`IRC_TEST_ADDR` and `MONGO_TEST_URI` (plus `-v` so their output shows in Test
Results). The dev network has to be up first, otherwise they fail with
"connection refused".

## Auto-voice in #nyaannounce

The seed already does this on every start. By hand (e.g. for another
channel), the commands are the same as on Rizon, from a registered nick with
ops in the channel:

```
/msg ChanServ REGISTER #nyaannounce NekoNeko announcements
/msg ChanServ VOP #nyaannounce ADD NekoNeko
```

## How close is this to Rizon?

The same as Rizon:
- **IRC server:** plexus4, configured from Rizon's own `doc/reference.conf`
  (cloaking, reserved services nicks, channel and server-hiding settings).
- **Services:** Anope, linked with its `plexus` protocol module, so NickServ
  can force nick changes the way it does on Rizon.
- **NickServ commands:** `RECOVER`, `GHOST`, `RELEASE`, `IDENTIFY`, and nick
  protection that renames you after 1 minute if you don't identify.

Different, on purpose:
- **Names:** `irc.goneko.test`, `services.goneko.test`, network
  `RizonDev`.
- **Connections:** plaintext only, no DNS blacklist, and per-IP limits raised
  (everything local arrives from one Docker IP).
- **Registration:** no email confirmation and no 15-minute wait between
  `REGISTER`s.
- **Services version:** Rizon doesn't publish its services' exact version or
  config. Anope 2.1 makes `RECOVER` hand you the nick straight away; older
  services hold it and need `RELEASE`. The bot handles both.

## Changing the plexus config

`plexus/ircd.conf` is generated. Edit `plexus/make-ircd-conf.py`, then:

```sh
curl -sS https://gitlab.com/rizon/plexus4/-/raw/9eeef8711dca4a3b4b6a3a6b7d01b840c6b7e4ae/doc/reference.conf -o /tmp/reference.conf
python3 dev/irc/plexus/make-ircd-conf.py /tmp/reference.conf > dev/irc/plexus/ircd.conf
docker compose -f docker-compose.dev.yml up -d --build plexus
```

The fixed addresses (`172.30.53.10` plexus, `.11` anope) appear in
`docker-compose.dev.yml`, `make-ircd-conf.py` and `anope/anope.conf`. Change all
three if the subnet clashes with something on your machine.
