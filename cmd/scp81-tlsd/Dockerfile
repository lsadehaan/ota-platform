# scp81-tlsd in a container. Build context: this directory.
# It shares SCP81_SOCKET_DIR and the group of its sockets with the engine (docs/scp81.md).
FROM debian:bookworm-slim AS build
RUN apt-get update && apt-get install -y --no-install-recommends gcc libc6-dev libssl-dev make && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY Makefile scp81-tlsd.c ./
RUN make

FROM debian:bookworm-slim
# openssl: healthcheck.sh makes a real handshake
RUN apt-get update && apt-get install -y --no-install-recommends libssl3 openssl && rm -rf /var/lib/apt/lists/*
COPY --from=build /src/scp81-tlsd /usr/local/bin/scp81-tlsd
COPY --chmod=0755 healthcheck.sh /usr/local/bin/scp81-healthcheck
USER 10081:10081
ENTRYPOINT ["scp81-tlsd"]
