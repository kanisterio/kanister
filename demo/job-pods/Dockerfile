# Builds the programs of the demo from the current code. demo.sh then builds the
# images from them with the Dockerfiles of the releases.
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ENV CGO_ENABLED=0
# The system of the computer that runs kanctl
ARG HOST_OS=linux
RUN --mount=type=cache,target=/root/.cache/go-build \
    mkdir -p /out/controller /out/kando && \
    go build -ldflags="-s -w" -o /out/controller/ ./cmd/controller && \
    go build -ldflags="-s -w" -o /out/kando/ ./cmd/kando ./cmd/kando-pipe && \
    GOOS=$HOST_OS go build -ldflags="-s -w" -o /out/kanctl ./cmd/kanctl && \
    cp LICENSE /out/kando/

# The tests that need a cluster, and the kopia program that they compare with
FROM build AS tests
RUN --mount=type=cache,target=/root/.cache/go-build \
    GOBIN=/usr/local/bin go install "github.com/kopia/kopia@$(go list -m -f '{{.Version}}' github.com/kopia/kopia)" && \
    go test -c -o /tests/ ./pkg/controller ./pkg/kandojob
COPY demo/job-pods/run-tests.sh /tests/run-tests.sh
CMD ["/tests/run-tests.sh"]

FROM scratch
COPY --from=build /out /
