# syntax=docker/dockerfile:1
# Base images are pinned by digest and updated by Dependabot. When the golang tag
# changes, set go-version in .github/workflows/ci.yml to it and rerun
# scripts/third-party-licenses.sh; CI fails until both are done.
# The build stage runs on the build machine and cross-compiles for the target.
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/commandcenter ./cmd/commandcenter \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/commandcenter /usr/local/bin/commandcenter
# The licenses and notices of the project and of everything linked into the binary.
COPY LICENSE-MIT LICENSE-APACHE NOTICE THIRD_PARTY_LICENSES.txt /usr/share/doc/commandcenter/
# /data is owned by the nonroot user so a new named volume inherits that ownership.
COPY --from=build --chown=65532:65532 /out/data /data
EXPOSE 8081
VOLUME ["/data"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/usr/local/bin/commandcenter", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/commandcenter"]
# No -config: the default is /etc/commandcenter/config.yaml, with the repolite fallback.
CMD ["serve"]
