FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd cmd
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /hephaestus ./cmd

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /hephaestus /hephaestus
# alerts.json and the other saved files are written here, mount a volume to keep it.
WORKDIR /data
ENTRYPOINT ["/hephaestus"]
