FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder

WORKDIR /build

COPY go.mod go.sum* ./
RUN go mod download

COPY *.go ./
COPY internal/ internal/

RUN CGO_ENABLED=0 GOOS=linux go build -o zitadel-init .

RUN set -eu; \
    mkdir -p /dependency-licenses; \
    CGO_ENABLED=0 GOOS=linux go list -deps -f '{{with .Module}}{{if not .Main}}{{.Dir}}{{end}}{{end}}' . > /module-dirs; \
    sort -u /module-dirs | while IFS= read -r module; do \
      [ -n "$module" ] || continue; \
      target="/dependency-licenses/${module#/go/pkg/mod/}"; \
      for notice in "$module"/LICENSE* "$module"/COPYING* "$module"/NOTICE*; do \
        [ -f "$notice" ] || continue; \
        install -D -m 0644 "$notice" "$target/${notice##*/}"; \
      done; \
    done

# Runtime stage, distroless eliminates all OS-level CVEs
# Uses nonroot variant for security; docker-compose overrides to host UID for volume writes
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --from=builder /build/zitadel-init /zitadel-init
COPY LICENSE NOTICE /usr/share/licenses/stackweaver/
COPY --from=builder /usr/local/go/LICENSE /usr/local/go/PATENTS /usr/share/licenses/stackweaver/go/
COPY --from=builder /dependency-licenses/ /usr/share/licenses/stackweaver/dependencies/

LABEL org.opencontainers.image.licenses="Apache-2.0"

ENTRYPOINT ["/zitadel-init"]
