ARG RUNTIME_IMAGE=alpine:3
FROM ${RUNTIME_IMAGE}
ARG TARGETARCH
ADD fwdpanel_linux_${TARGETARCH}.tar.gz /opt/
RUN cd /opt/fwdpanel && sha256sum -c SHA256SUMS && \
    (test -s /etc/ssl/certs/ca-certificates.crt || apk add --no-cache ca-certificates)
WORKDIR /opt/backend
EXPOSE 8080
ENTRYPOINT ["/opt/fwdpanel/panel"]
CMD ["-update-repo="]
