# Build one small program, then copy only that into an image with nothing else in it.
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG GOFLAGS # for example -p=2, to build with less CPU
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /tomato ./cmd/tomato

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /tomato /tomato
ENTRYPOINT ["/tomato"]
