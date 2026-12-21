# Build with build.sh. The Windows disk stays on the VM host.
FROM debian:trixie-slim@sha256:020c0d20b9880058cbe785a9db107156c3c75c2ac944a6aa7ab59f2add76a7bd
ENV CUA_TELEMETRY=0
RUN test "$(dpkg --print-architecture)" = amd64 \
    && apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl qemu-system-x86 qemu-utils ovmf libslirp0 swtpm procps \
    && rm -rf /var/lib/apt/lists/*
RUN curl --fail --location --retry 3 --silent --show-error \
        https://github.com/trycua/cua/releases/download/cua-sdk-v0.31.13/cua-cli-0.31.13-linux-x64.tar.gz -o /tmp/cua.tar.gz \
    && echo 'a309f78097477d024e72d63fc820ebed573222849188921bc8ac070b2554c198  /tmp/cua.tar.gz' | sha256sum -c - \
    && tar -xzf /tmp/cua.tar.gz -C /usr/local/bin cua cua-spacesd-linux-x86_64 cua-microvm-init \
    && chmod 755 /usr/local/bin/cua* \
    && rm /tmp/cua.tar.gz \
    && cua --version
WORKDIR /opt/windows
COPY provider dagger.exe step.exe status.ps1 run.ps1 ./
ENTRYPOINT ["/opt/windows/provider"]
