# Snapshot pins the renderer, encoder, and their transitive libraries.
FROM debian:bookworm-20250224-slim@sha256:12c396bd585df7ec21d5679bb6a83d4878bc4415ce926c9e5ea6426d23c60bdc
RUN mv /etc/apt/sources.list.d/debian.sources /etc/apt/debian.sources.disabled && \
    printf 'deb [check-valid-until=no] http://snapshot.debian.org/archive/debian/20250224T000000Z bookworm main\n' > /etc/apt/sources.list && \
    apt-get -o Acquire::Check-Valid-Until=false update && \
    apt-get install -y --no-install-recommends librsvg2-bin icoutils imagemagick && \
    ln -s /usr/bin/convert /usr/local/bin/magick
