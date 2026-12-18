# sure-sync container image.
#
# Only the sync CLI is built, so the daemon is not part of this image: run the
# container with --once (for example `docker run ... sure-sync --config ... --once`).
#
# Build stage: pinned to golang:1.27.4-alpine by index digest.
# Final stage: distroless static (nonroot), pinned by index digest.

FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN mkdir -p /out \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/sure-sync ./cmd/sure-sync

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --from=build /out/sure-sync /usr/local/bin/sure-sync

USER nonroot:nonroot

ENTRYPOINT ["/usr/local/bin/sure-sync"]
