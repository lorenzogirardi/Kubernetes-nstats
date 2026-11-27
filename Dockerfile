# build: lg-go toolchain image (CGO_ENABLED=0, -trimpath already set)
FROM lgirardi/lg-go:1.27.4-20261122 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN go test ./... && go build -ldflags "-s -w" -o /out/nstats .

# run: distroless glibc base (no shell, no package manager)
FROM lgirardi/lg-base:20261122
LABEL org.opencontainers.image.source="https://github.com/lorenzogirardi/Kubernetes-nstats"
COPY --from=build /out/nstats /usr/local/bin/nstats
# AF_PACKET needs CAP_NET_RAW: run as root with every other capability dropped
# (securityContext: drop ALL, add NET_RAW, readOnlyRootFilesystem).
USER 0:0
ENTRYPOINT ["/usr/local/bin/nstats"]
