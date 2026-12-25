# Container for Cloud Run: `expctl serve` with in-memory stores (no ClickHouse/Redis).
# -auth gateway: the admin API trusts the scopes Apigee forwards. Safe only because
# the Cloud Run service is private and only the Apigee proxy may invoke it.
# Cloud Run sets PORT; serve listens on it and drains on SIGTERM.
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Tests run in the image build, so a Cloud Run deploy of a broken tree fails early.
RUN go test ./...
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /expctl ./cmd/expctl

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /expctl /expctl
USER nonroot:nonroot
ENTRYPOINT ["/expctl", "serve", "-auth", "gateway"]
