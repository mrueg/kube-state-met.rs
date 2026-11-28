# kube-state-met.rs: static musl binary on distroless (ADR-009).
#   docker buildx build --platform linux/amd64,linux/arm64 -t kube-state-metrics-rs .
# The build stage runs on the build host and cross-compiles with cargo-zigbuild
# (zig is the C compiler for ring and the linker), so no emulation is needed.
FROM --platform=$BUILDPLATFORM rust:1.100-bookworm AS build
ARG TARGETARCH
# zig 0.15.1 from ziglang.org, checked against the published SHA-256 for the
# build host's architecture (https://ziglang.org/download/index.json).
RUN set -eu; \
    arch="$(uname -m)"; \
    case "$arch" in \
      x86_64) sum=c61c5da6edeea14ca51ecd5e4520c6f4189ef5250383db33d01848293bfafe05 ;; \
      aarch64) sum=bb4a8d2ad735e7fba764c497ddf4243cb129fece4148da3222a7046d3f1f19fe ;; \
      *) echo "no zig checksum for $arch" >&2; exit 1 ;; \
    esac; \
    curl -fsSLo /tmp/zig.tar.xz "https://ziglang.org/download/0.15.1/zig-$arch-linux-0.15.1.tar.xz"; \
    echo "$sum  /tmp/zig.tar.xz" | sha256sum -c -; \
    mkdir /opt/zig; \
    tar -xJf /tmp/zig.tar.xz -C /opt/zig --strip-components=1; \
    rm /tmp/zig.tar.xz; \
    ln -s /opt/zig/zig /usr/local/bin/zig
RUN cargo install --locked cargo-zigbuild
RUN case "$TARGETARCH" in \
      amd64) echo x86_64-unknown-linux-musl > /target ;; \
      arm64) echo aarch64-unknown-linux-musl > /target ;; \
      *) echo "unsupported arch $TARGETARCH" && exit 1 ;; \
    esac \
 && rustup target add "$(cat /target)"
WORKDIR /src
COPY . .
RUN cargo zigbuild --release --locked -p kube-state-metrics --target "$(cat /target)" \
 && cp "target/$(cat /target)/release/kube-state-metrics" /kube-state-metrics

FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.source="https://github.com/mrueg/kube-state-met.rs" \
      org.opencontainers.image.licenses="Apache-2.0"
COPY --from=build /src/LICENSE /src/NOTICE /
COPY --from=build /kube-state-metrics /kube-state-metrics
USER 65534
ENTRYPOINT ["/kube-state-metrics", "--port=8080", "--telemetry-port=8081"]
EXPOSE 8080 8081
