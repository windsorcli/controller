FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -o /out/ ./tests/e2e/cmd/windsor ./tests/e2e/cmd/outcome ./tests/e2e/cmd/receiver ./tests/e2e/cmd/sender

# The image runner:dev of the root Dockerfile, with the stub on its PATH.
FROM runner:dev AS runner
COPY --from=build /out/windsor /usr/local/bin/windsor

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS stub
COPY --from=build /out/ /usr/local/bin/
USER 65532:65532
ENTRYPOINT ["windsor"]
