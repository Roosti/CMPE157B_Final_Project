FROM golang:1.25-alpine AS build
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY sql ./sql
RUN CGO_ENABLED=0 go build -trimpath -o /server ./cmd/server \
    && CGO_ENABLED=0 go build -trimpath -o /seed ./cmd/seed \
    && CGO_ENABLED=0 go build -trimpath -o /benchmark ./cmd/benchmark

FROM scratch AS benchmark
COPY --from=build /benchmark /benchmark
USER 65532:65532
ENTRYPOINT ["/benchmark"]

FROM scratch AS seed
COPY --from=build /seed /seed
COPY sql /sql
USER 65532:65532
ENTRYPOINT ["/seed"]

FROM scratch AS server
COPY --from=build /server /server
USER 65532:65532
ENTRYPOINT ["/server"]
