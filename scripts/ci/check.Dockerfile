# Tools for `make test` and `make check`: Go, a C compiler (for -race) and the Postgres version the app uses.
FROM postgres:17-bookworm
RUN apt-get update && apt-get install -y --no-install-recommends gcc libc6-dev ca-certificates
COPY --from=golang:1.27-bookworm /usr/local/go /usr/local/go
RUN useradd -m dev && mkdir -p /cache && chown dev /cache
ENV PATH=/usr/local/go/bin:$PATH GOMODCACHE=/cache/mod GOCACHE=/cache/build GOFLAGS=-buildvcs=false
USER dev
WORKDIR /src
