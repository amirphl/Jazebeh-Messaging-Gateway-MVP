# syntax=docker/dockerfile:1
FROM swaggerapi/swagger-ui:v5.32.15@sha256:9ae209e3791e6fa78e1426769bf54562a043caa969287bfd3779428ece4930e5 AS swagger
FROM golang:1.27.5-alpine3.25@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=swagger /usr/share/nginx/html/swagger-ui.css /src/swagger/swagger-ui.css
COPY --from=swagger /usr/share/nginx/html/swagger-ui-bundle.js /src/swagger/swagger-ui-bundle.js
RUN go test -mod=readonly ./... && CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags='-s -w' -o /out/jazebeh .
FROM alpine:3.23.8@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2
RUN apk add --no-cache ca-certificates tzdata && addgroup -S jazebeh && adduser -S -G jazebeh jazebeh
WORKDIR /app
COPY --from=build /out/jazebeh /app/jazebeh
USER jazebeh
EXPOSE 8080
ENTRYPOINT ["/app/jazebeh"]
CMD ["serve"]
