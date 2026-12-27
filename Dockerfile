# Container for `expctl serve`. Point it at MongoDB (MONGO_URI) and Redis
# (-redis) to run several instances; without them it keeps the config in
# memory, which is right for one instance only.
# The admin API uses OAuth 2.0: it reads its clients from OAUTH_CLIENTS_FILE and
# the token-signing key from OAUTH_SIGNING_KEY_FILE (mount both as secrets, the
# same key on every admin instance); run serving-only instances with -admin=false.
# PORT (set by Cloud Run and similar platforms) wins over the default :8089,
# and serve drains on SIGTERM.
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Tests run in the image build, so a deploy of a broken tree fails early.
RUN go test ./...
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /expctl ./cmd/expctl

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /expctl /expctl
USER nonroot:nonroot
ENTRYPOINT ["/expctl", "serve"]
