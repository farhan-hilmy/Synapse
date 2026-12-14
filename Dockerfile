# Synapse: one static binary on a distroless base, running as a non-root user.
#   docker build -t synapse .
#   docker run --env-file .env -p 8080:8080 synapse
FROM docker.io/library/golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/synapse ./cmd/synapse

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/synapse /synapse
ENV SYNAPSE_HTTP_ADDR=:8080
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/synapse"]
CMD ["serve"]
