FROM kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed

# Install debugging tools
RUN apt-get update && \
    apt-get install -y \
        tcpdump \
        iputils-ping \
        traceroute \
        iproute2 \
        iptables \
        nftables \
        ethtool \
        conntrack \
        dnsutils \
        netcat-openbsd \
        bpftool \
        curl \
        vim \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*
