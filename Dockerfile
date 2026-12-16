# The bus as a service (docs/servicio.md). The local bus needs no container.
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /ainterlinked-server ./cmd/ainterlinked-server
RUN mkdir /datos

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /ainterlinked-server /ainterlinked-server
# The state file lives here: mount a volume of its own.
COPY --from=build --chown=nonroot:nonroot /datos /datos
EXPOSE 7718
ENTRYPOINT ["/ainterlinked-server"]
CMD ["servir"]
