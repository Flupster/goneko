#!/usr/bin/env bash
# Build a fresh dev network, run the whole test suite against it, and if
# everything passes, start the dev bot on it.
#
#   scripts/dev-test.sh             # test, then launch the app
#   scripts/dev-test.sh --no-app    # test only
#   scripts/dev-test.sh --down      # stop and remove all the dev containers
#   scripts/dev-test.sh --no-fetch  # never download the nyaa.si page (CI);
#                                   # the tests that need it are skipped
#   scripts/dev-test.sh --prebuilt  # use the plexus/anope images already
#                                   # built (CI builds them with a cache)
#
# Uses docker-compose.dev.yml: Mongo + plexus4 + Anope, seeded with
# NekoNeko and #nyaannounce. Everything starts empty on every run.
# Don't have a `go run .` bot connected at the same time: the launched app
# would fight it for NekoNeko and double the nyaa request rate.

set -euo pipefail
cd "$(dirname "$0")/.."

launch_app=true
down=false
fetch=true
build=--build
for arg in "$@"; do
	case "$arg" in
	--no-app) launch_app=false ;;
	--down) down=true ;;
	--no-fetch) fetch=false ;;
	--prebuilt) build=--no-build ;;
	-h | --help)
		sed -n '2,16p' "$0" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*)
		echo "unknown option: $arg (try --help)" >&2
		exit 2
		;;
	esac
done

compose=(docker compose -f docker-compose.dev.yml)
step() { printf '\n\033[1m==> %s\033[0m\n' "$*"; }

if $down; then
	step "Stopping and removing the dev containers"
	# The dev stack keeps no data (tmpfs), so there's nothing else to clean
	# up. The cached nyaa.si page in /tmp is kept for next time.
	"${compose[@]}" down --remove-orphans
	exit 0
fi

step "Stopping the dev app (if running)"
# So it isn't scraping nyaa or holding NekoNeko while the tests run.
app_was_running=$("${compose[@]}" ps --status running --quiet app)
"${compose[@]}" rm --stop --force app

# The parser and announcement tests run against a real nyaa.si front page.
# It isn't committed: fetch it once and keep reusing it (delete the file to
# get a fresh one).
export NYAA_INDEX="${NYAA_INDEX:-/tmp/goneko/nyaa-index.html}"
step "nyaa.si front page for the tests"
if [ -s "$NYAA_INDEX" ]; then
	echo "using $NYAA_INDEX (delete it to fetch a fresh copy)"
elif ! $fetch; then
	echo "not downloading it (--no-fetch): the tests that need it will be skipped"
else
	if [ -n "$app_was_running" ]; then
		# nyaa bans clients that request too often, and the app we just
		# stopped may have scraped it a moment ago.
		echo "waiting 30s first: the dev app was running and may have just scraped nyaa"
		sleep 30
	fi
	mkdir -p "$(dirname "$NYAA_INDEX")"
	tmp=$(mktemp "$NYAA_INDEX.XXXXXX")
	# Same page and User-Agent as the bot; nyaa sends it gzipped regardless.
	if ! curl -fsS --compressed -A 'goneko/1.0' -o "$tmp" 'https://nyaa.si/?p=0'; then
		rm -f "$tmp"
		echo "couldn't download the nyaa.si front page" >&2
		exit 1
	fi
	if ! grep -q 'torrent-list' "$tmp"; then
		rm -f "$tmp"
		echo "nyaa.si didn't return the torrent listing (blocked or changed?); not saving it" >&2
		exit 1
	fi
	mv "$tmp" "$NYAA_INDEX"
	echo "saved $NYAA_INDEX"
fi

step "Building and starting a fresh network (mongo, plexus, anope, seed)"
# --force-recreate: new containers, so the in-memory data starts empty.
# With --prebuilt, --no-build: fail if the images are missing rather than
# quietly spending minutes compiling them.
"${compose[@]}" up -d "$build" --force-recreate mongo plexus anope seed

step "Waiting for the seed to register NekoNeko and #nyaannounce"
"${compose[@]}" wait seed >/dev/null 2>&1 || true
seed_exit=$("${compose[@]}" ps --all seed --format '{{.ExitCode}}')
if [ "$seed_exit" != "0" ]; then
	"${compose[@]}" logs --no-log-prefix seed >&2
	echo "seed failed (exit code ${seed_exit:-unknown}); network left running for debugging" >&2
	exit 1
fi
"${compose[@]}" logs --no-log-prefix seed

step "Waiting for Mongo"
for _ in $(seq 1 30); do
	if "${compose[@]}" exec -T mongo mongosh --quiet -u neko -p neko \
		--eval 'db.runCommand({ ping: 1 }).ok' >/dev/null 2>&1; then
		break
	fi
	sleep 1
done

step "Running the test suite"
if ! IRC_TEST_ADDR=127.0.0.1:6667 \
	MONGO_TEST_URI="mongodb://neko:neko@localhost:27017/neko_test?authSource=admin" \
	go test -count=1 -race ./...; then
	echo >&2
	echo "tests failed; network left running for debugging, app not started" >&2
	exit 1
fi

if ! $launch_app; then
	step "Tests passed (--no-app: not starting the app)"
	exit 0
fi

step "Tests passed, starting the dev app"
"${compose[@]}" up -d --build app
echo
echo "The bot is up as NekoNeko in #nyaannounce on 127.0.0.1:6667."
echo "Follow it with: docker compose -f docker-compose.dev.yml logs -f app"
