#first stage - builder
FROM gravitl/go-builder:1.26.0 AS builder
ARG tags
ARG version=""
ARG revision=""
ARG commit=""
ARG build_date=""
WORKDIR /app
COPY . .

# Only override main.version when an explicit version build-arg is provided,
# so local/dev builds keep the hardcoded product version in main.go.
RUN LDFLAGS="-s -w \
	-X main.buildRevision=${revision} \
	-X main.gitCommit=${commit} \
	-X main.buildDate=${build_date}"; \
	if [ -n "${version}" ]; then LDFLAGS="${LDFLAGS} -X main.version=${version}"; fi; \
	GOOS=linux CGO_ENABLED=1 go build -ldflags="${LDFLAGS}" -tags ${tags} .
# RUN go build -tags=ee . -o netmaker main.go
FROM alpine:3.25.0

ARG version=""
ARG revision=""
ARG commit=""
ARG build_date=""

LABEL org.opencontainers.image.version="${version}" \
	org.opencontainers.image.revision="${commit}" \
	org.opencontainers.image.created="${build_date}" \
	org.opencontainers.image.source="https://github.com/gravitl/netmaker" \
	netmaker.build.revision="${revision}"

# add a c lib
# set the working directory
WORKDIR /root/
RUN apk upgrade --no-cache
RUN apk add --no-cache sqlite
RUN mkdir -p /etc/netclient/config
COPY --from=builder /app/netmaker .
COPY --from=builder /app/config config
EXPOSE 8081
EXPOSE 6060
ENTRYPOINT ["./netmaker"]
