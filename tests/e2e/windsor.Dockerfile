FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
# The windsor of the tests with a name that starts with windsor-. It can be a
# release, a pre-release, or a commit of github.com/windsorcli/cli.
# renovate: windsor-cli
ARG WINDSOR_VERSION=8043f8d3b0e6a7441a927b6a424313ed0e640ddc
ARG TARGETOS TARGETARCH
# Go refuses GOBIN for another platform and uses a folder in /go/bin instead.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go install -trimpath "github.com/windsorcli/cli/cmd/windsor@$WINDSOR_VERSION" && \
    mkdir /out && find /go/bin -name windsor -type f -exec mv {} /out/windsor \;

# The binary alone, for the machine that runs the tests.
FROM scratch AS windsor
COPY --from=build /out/windsor /windsor

# The image runner:dev of the root Dockerfile, with windsor on its PATH.
FROM runner:dev AS runner
COPY --from=build /out/windsor /usr/local/bin/windsor

# The program windsor-project runs this image to delete the files that containers
# wrote as root.
FROM busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028 AS remover
