FROM golang:1.27-alpine AS build
ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY}
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/apihub .

FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata && adduser -D -H -u 10001 apihub
COPY --from=build /out/apihub /usr/local/bin/apihub
RUN mkdir -p /data && chown apihub:apihub /data
USER apihub
WORKDIR /data
ENV ADDR=:8080 DATA_DIR=/data TZ=Asia/Shanghai
EXPOSE 8080
VOLUME ["/data"]
ENTRYPOINT ["apihub"]
