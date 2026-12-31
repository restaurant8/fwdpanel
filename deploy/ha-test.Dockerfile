# Local integration fixture only. No build context or host mounts required.
FROM debian:bookworm-slim
RUN printf '#!/bin/sh\nexit 101\n' >/usr/sbin/policy-rc.d && chmod 755 /usr/sbin/policy-rc.d \
    && apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install --no-install-recommends -y \
       postgresql-15 patroni etcd-server python3-etcd haproxy openssl \
    && rm -rf /var/lib/apt/lists/*
USER postgres
WORKDIR /tmp
ENV PATH="/usr/lib/postgresql/15/bin:${PATH}"
