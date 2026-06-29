# syntax=docker/dockerfile:1
# Multi-stage build for the single codeatlas binary (ADR-0010 modular monolith).
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/codeatlas ./cmd/codeatlas

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/codeatlas /usr/local/bin/codeatlas
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/codeatlas"]
CMD ["serve"]
