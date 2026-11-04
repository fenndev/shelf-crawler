# shelf-crawler: one static Go binary. Mount the data directory at /data (shared with the web app).
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /shelf-crawler ./cmd/shelf-crawler

FROM gcr.io/distroless/static-debian12
COPY --from=build /shelf-crawler /shelf-crawler
COPY registry /registry
ENV SHELF_DATA=/data
VOLUME /data
ENTRYPOINT ["/shelf-crawler"]
CMD ["run"]
