# Anope IRC services (NickServ, ChanServ, ...) for the local dev network.
#
# Built from source because the official anope/anope image only ships 2.0,
# which has RECOVER but not the GHOST/RELEASE commands Rizon documents. 2.1
# keeps them as aliases of RECOVER.

# ---- build ----
FROM debian:bookworm-slim AS build
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates curl build-essential cmake \
    && rm -rf /var/lib/apt/lists/*

# Pinned: 2.1.27 (2026-09-15).
ARG ANOPE_VERSION=2.1.27
RUN curl -fsSL "https://github.com/anope/anope/archive/refs/tags/${ANOPE_VERSION}.tar.gz" \
        | tar -xz -C / \
    && mv "/anope-${ANOPE_VERSION}" /src
WORKDIR /src
RUN cmake -B build -DCMAKE_BUILD_TYPE=Release -DINSTDIR=/anope \
    && cmake --build build -j"$(nproc)" \
    && cmake --install build

# ---- runtime ----
FROM debian:bookworm-slim
RUN useradd --system --home-dir /anope anope
COPY --from=build /anope /anope

# NickServ: start from Anope's shipped config and change only what a local
# network without email needs (Rizon confirms registrations by email).
RUN sed -e 's/^\(\s*\)registration = "code"/\1registration = "none"/' \
        -e 's/^\(\s*\)forceemail = yes/\1forceemail = no/' \
        -e 's/^\(\s*\)regdelay = 15m/\1regdelay = 1s/' \
        /anope/conf/nickserv.example.conf > /anope/conf/nickserv.conf \
    && grep -q 'registration = "none"' /anope/conf/nickserv.conf \
    && grep -q 'forceemail = no' /anope/conf/nickserv.conf \
    && grep -q 'regdelay = 1s' /anope/conf/nickserv.conf

COPY anope.conf /anope/conf/anope.conf
RUN chown -R anope:anope /anope/data /anope/logs 2>/dev/null || chown -R anope:anope /anope
USER anope
WORKDIR /anope
CMD ["/anope/bin/anope", "--nofork"]
