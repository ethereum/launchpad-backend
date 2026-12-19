# One image for both modes: pass `api` or `deposit-indexer` as the command.

FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# cgo is on for blst (deposit signature verification). The runtime image
# provides the glibc it links against.
ARG VERSION=dev
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/launchpad-backend ./cmd/launchpad-backend

# glibc, CA certificates and a nonroot user; no shell.
FROM gcr.io/distroless/base-debian12:nonroot
COPY --from=build /out/launchpad-backend /launchpad-backend
EXPOSE 8080 9090
ENTRYPOINT ["/launchpad-backend"]
CMD ["api"]
