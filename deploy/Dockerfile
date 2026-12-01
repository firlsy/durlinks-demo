# Go single-binary image: public :8789 + admin :8788 in one process
# Build context = repository root
#   docker build -f deploy/Dockerfile -t durlinks-demo:latest .
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY src/Durlinks.GoServer/go.mod src/Durlinks.GoServer/go.sum ./
RUN go mod download
COPY src/Durlinks.GoServer/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /durlinks-server .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata && mkdir -p /app/data /app/templates
WORKDIR /app
COPY --from=build /durlinks-server /app/durlinks-server
# Import templates are go:embed'ed into the binary; /app/templates is kept for custom template overrides
EXPOSE 8789 8788
ENTRYPOINT ["/app/durlinks-server"]
