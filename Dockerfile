# ---- build ----
FROM golang:1.24-alpine AS build
WORKDIR /src

COPY . .
# `go mod tidy` resolves dependencies and writes go.sum when it is missing;
# it is a no-op once go.sum is committed.
RUN go mod tidy && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/url-shortener ./cmd/server

# ---- run ----
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/url-shortener /url-shortener
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/url-shortener"]
