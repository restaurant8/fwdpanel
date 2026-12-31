ARG RUNTIME_IMAGE=alpine:3
FROM ${RUNTIME_IMAGE}
ARG TARGETARCH
ADD fwdpanel_linux_${TARGETARCH}.tar.gz /opt/
WORKDIR /opt/backend
EXPOSE 8080
ENTRYPOINT ["/opt/fwdpanel/panel"]
CMD ["-update-repo="]
