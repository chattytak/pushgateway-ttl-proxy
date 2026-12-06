# Built by GoReleaser, which places the binary for each platform in the build
# context. Do not build the binary here.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
ARG TARGETPLATFORM
COPY LICENSE NOTICE /licenses/
COPY third_party/ /licenses/third_party/
COPY $TARGETPLATFORM/pushgateway-ttl-proxy /bin/pushgateway-ttl-proxy
USER 65532:65532
EXPOSE 10091
ENTRYPOINT ["/bin/pushgateway-ttl-proxy"]
