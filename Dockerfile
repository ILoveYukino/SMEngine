FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/sme ./cmd/sme

FROM alpine:3.21
RUN apk add --no-cache ca-certificates
WORKDIR /app
COPY --from=build /out/sme /usr/local/bin/sme
COPY web ./web
COPY migrations ./migrations
EXPOSE 8080
ENTRYPOINT ["sme"]
