#!/usr/bin/env python3
"""Seed the throwaway dev IRC network with what the bot expects to find.

docker-compose.dev.yml keeps no data, so every fresh start has an empty
Anope. This runs once after services link, before the bot starts, and sets
things up the way they are on Rizon:

- NekoNeko is a registered nick (password nekoneko-dev-only), so the bot can
  IDENTIFY and RECOVER it.
- #nyaannounce is registered to NekoAdmin with NekoNeko on its VOP list, so
  the bot is auto-voiced.

NekoAdmin is a services root (see anope.conf), which lets it give itself ops
with OperServ even if someone else is already in the channel. All of this is
dev-only; none of it touches Rizon.
"""

import socket
import sys
import time

HOST, PORT = "plexus", 6667
BOT, BOT_PASSWORD = "NekoNeko", "nekoneko-dev-only"
ADMIN, ADMIN_PASSWORD = "NekoAdmin", "nekoadmin-dev-only"
CHANNEL = "#nyaannounce"


def log(msg):
    print(f"seed: {msg}", flush=True)


_last_connect = 0.0


class Client:
    """Just enough IRC to register and talk to services."""

    def __init__(self, nick):
        # Rizon's plexus config allows one connection per IP per second
        # (throttle_num/throttle_time) and resets anything faster.
        global _last_connect
        time.sleep(max(0.0, _last_connect + 1.5 - time.monotonic()))
        _last_connect = time.monotonic()

        self.nick = nick
        self.sock = socket.create_connection((HOST, PORT), timeout=30)
        self.file = self.sock.makefile("r", encoding="utf-8", errors="replace")
        self.send(f"NICK {nick}")
        self.send(f"USER {nick} 0 * :goneko dev seed")
        # Plexus PINGs during sign-on and waits for the PONG.
        self.wait(lambda p: p[1] == "001", "welcome")

    def send(self, line):
        self.sock.sendall((line + "\r\n").encode())

    def lines(self):
        for raw in self.file:
            line = raw.rstrip("\r\n")
            parts = line.split(" ")
            if parts[0] == "PING":
                self.send("PONG " + parts[1])
                continue
            if len(parts) > 1:
                yield line, parts

    def wait(self, match, what, timeout=20):
        deadline = time.monotonic() + timeout
        for line, parts in self.lines():
            if match(parts):
                return line
            if time.monotonic() > deadline:
                break
        raise RuntimeError(f"{self.nick}: no {what}")

    def service(self, service, command, expect):
        """Send a command to a service and wait for a NOTICE containing one of expect."""
        self.send(f"PRIVMSG {service} :{command}")

        def matched(p):
            if p[0].lower().startswith(f":{service.lower()}!") and p[1] == "NOTICE":
                text = " ".join(p[3:])
                return any(e in text for e in expect)
            return False

        reply = self.wait(matched, f"{service} reply to {command.split()[0]}")
        text = reply.split(" :", 1)[-1]
        log(f"{self.nick} -> {service} {command.split()[0]}: {text}")
        return text

    def quit(self):
        self.send("QUIT :seeded")
        self.sock.close()


def connect(nick):
    """Client(nick), retried: plexus refuses a connection that comes within a
    second of another from the same IP ("Trying to reconnect too fast"), and
    HexChat reconnecting after a restart shares our Docker gateway IP."""
    for attempt in range(1, 6):
        try:
            return Client(nick)
        except (OSError, RuntimeError) as e:
            log(f"{nick}: connection refused ({e}), retrying ({attempt}/5)")
            time.sleep(2)
    sys.exit(f"seed: {nick} couldn't connect")


def wait_for_services():
    """Retry until plexus accepts connections and NickServ answers."""
    for attempt in range(60):
        try:
            c = Client(f"NekoSeed{attempt}")
            c.send("PRIVMSG NickServ :HELP")
            # 401 "No such nick" = services haven't linked yet.
            reply = c.wait(lambda p: p[1] == "401" or (p[1] == "NOTICE" and p[0].lower().startswith(":nickserv!")),
                           "NickServ")
            c.quit()
            if " 401 " not in reply:
                return
        except (OSError, RuntimeError):
            pass
        time.sleep(2)
    sys.exit("seed: services never came up")


def main():
    """Safe to run again on a network that's already seeded (e.g. a second
    `docker compose up` while the stack is running): it checks what exists
    and only does what's missing."""
    wait_for_services()
    log("services are up")

    admin = connect(ADMIN)
    reply = admin.service("NickServ", f"REGISTER {ADMIN_PASSWORD}", ["registered.", "is already registered!"])
    if "already" in reply:
        admin.service("NickServ", f"IDENTIFY {ADMIN} {ADMIN_PASSWORD}", ["Password accepted", "already identified"])
    # OperServ only answers IRC operators, so oper up with the dev plexus
    # login (the operator {} block in ../plexus/ircd.conf).
    admin.send("OPER admin admin")
    admin.wait(lambda p: p[1] == "381", "oper (381 RPL_YOUREOPER)")

    if "isn't registered" in admin.service("NickServ", f"INFO {BOT}", ["isn't registered", "Information about nick"]):
        register_bot_nick(admin)
    else:
        log(f"{BOT} is already registered, leaving it alone")

    if "isn't registered" in admin.service("ChanServ", f"INFO {CHANNEL}", ["isn't registered", "Information"]):
        register_channel(admin)
    else:
        log(f"{CHANNEL} is already registered")
    # Adding again just replaces the entry, so this is always safe.
    admin.service("ChanServ", f"VOP {CHANNEL} ADD {BOT}", ["added to"])
    admin.quit()
    log("done")


def register_bot_nick(admin):
    # NickServ REGISTER registers the nick you're using, so we need NekoNeko
    # free. If someone has it (e.g. a `go run .` bot that was already
    # connected), rename them; a bot gets it back via RECOVER once it's
    # registered below.
    admin.send(f"ISON {BOT}")
    online = admin.wait(lambda p: p[1] == "303", "ISON reply")
    if BOT.lower() in online.split(" :", 1)[-1].lower().split():
        admin.service("OperServ", f"SVSNICK {BOT} {BOT}Seeded", ["now being changed"])
        time.sleep(1)

    bot = connect("NekoSeedReg")
    bot.send(f"NICK {BOT}")
    bot.wait(lambda p: p[1] == "NICK" and p[0].startswith(":NekoSeedReg!"), f"nick change to {BOT}")
    bot.service("NickServ", f"REGISTER {BOT_PASSWORD}", ["registered."])
    bot.quit()


def register_channel(admin):
    admin.send(f"JOIN {CHANNEL}")
    # The NAMES reply (353) after joining shows whether we're already an op:
    # the first person into an empty channel gets ops from the server.
    names = admin.wait(lambda p: p[1] == "353" and p[4] == CHANNEL, "NAMES reply")
    members = names.split(" :", 1)[-1].split()
    if f"@{ADMIN}" not in members and f"~{ADMIN}" not in members:
        # Someone else created the channel first: give ourselves ops.
        admin.send(f"PRIVMSG OperServ :MODE {CHANNEL} +o {ADMIN}")
        admin.wait(lambda p: p[1] == "MODE" and p[2] == CHANNEL and "+o" in p[3], "ops")
    admin.service("ChanServ", f"REGISTER {CHANNEL} NekoNeko announcements", ["registered under"])


if __name__ == "__main__":
    main()
