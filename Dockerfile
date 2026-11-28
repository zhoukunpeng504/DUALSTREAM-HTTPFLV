FROM golang:1.23 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /dualstream-httpflv .

FROM scratch
COPY --from=build /dualstream-httpflv /dualstream-httpflv
USER 65532:65532
EXPOSE 1397 1398
ENTRYPOINT ["/dualstream-httpflv"]
