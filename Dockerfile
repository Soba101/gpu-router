FROM golang:1.25.3 AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /gpu-router .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /gpu-router /gpu-router
# numeric, so Kubernetes runAsNonRoot can check it
USER 65532:65532
EXPOSE 8088
ENTRYPOINT ["/gpu-router"]
