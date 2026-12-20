FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /api ./cmd/api \
 && CGO_ENABLED=0 go build -o /webhook-receiver ./cmd/webhook-receiver

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /api /webhook-receiver /
EXPOSE 8080 9100
ENTRYPOINT ["/api"]
