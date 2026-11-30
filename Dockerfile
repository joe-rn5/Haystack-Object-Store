FROM golang:1.22-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -mod=vendor -trimpath -o /haystack .

FROM alpine:3.20
COPY --from=build /haystack /haystack
