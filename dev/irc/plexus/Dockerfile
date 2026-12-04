# Rizon's IRC server, plexus4, built from https://gitlab.com/rizon/plexus4
# for the local dev network. Build deps mirror plexus4's own .gitlab-ci.yml,
# plus libcrypt-dev, which libc6-dev stopped pulling in after 24.04.
#
# Ubuntu LTS releases only, bumped by hand (Dependabot ignores ubuntu: it
# can't tell LTS from interim releases). Next LTS: 28.04, April 2028.

# ---- build ----
FROM ubuntu:26.04 AS build
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates git gcc make m4 autoconf automake autogen libtool \
        libltdl-dev byacc flex libssl-dev libjansson-dev libcrypt-dev pkg-config \
    && rm -rf /var/lib/apt/lists/*

# Pinned: "plexus4 20260415_3-616" (2026-04-15).
ARG PLEXUS_COMMIT=9eeef8711dca4a3b4b6a3a6b7d01b840c6b7e4ae
RUN git clone https://gitlab.com/rizon/plexus4.git /src \
    && git -C /src checkout --quiet "$PLEXUS_COMMIT"
WORKDIR /src
RUN ./autogen.sh \
    && ./configure --prefix=/plexus --enable-libjansson \
    && make -j"$(nproc)" \
    && make install

# ---- runtime ----
FROM ubuntu:26.04
RUN apt-get update && apt-get install -y --no-install-recommends \
        libssl3t64 libltdl7 libjansson4 \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --home-dir /plexus ircd
COPY --from=build /plexus /plexus
COPY ircd.conf /plexus/etc/ircd.conf
RUN chown -R ircd:ircd /plexus/var /plexus/etc
USER ircd
WORKDIR /plexus
EXPOSE 6667 7000
CMD ["/plexus/bin/ircd", "-foreground"]
