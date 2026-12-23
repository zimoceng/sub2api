# syntax=docker/dockerfile:1

ARG RUST_VERSION=1

# ==============================================================================
# Stage 1: Native Rust builder (reqwest 0.12 + rustls 0.23 + aws-lc-rs)
# ==============================================================================
FROM rust:${RUST_VERSION}-slim-bookworm AS builder

ARG CARGO_BUILD_JOBS=1
ENV CARGO_BUILD_JOBS=${CARGO_BUILD_JOBS}
ENV CMAKE_BUILD_PARALLEL_LEVEL=${CARGO_BUILD_JOBS}

# Build dependencies required by aws-lc-sys (C/C++ compiler, CMake, Perl, pkg-config)
RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    cmake \
    perl \
    pkg-config \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /build

# Pre-build dependencies in a cached layer before copying real source
COPY Cargo.toml Cargo.lock ./
RUN mkdir -p src \
    && echo "fn main() {}" > src/main.rs \
    && cargo build --release --locked \
    && rm -rf src target/release/codex-tls-bridge target/release/deps/codex_tls_bridge*

# Compile the real binary
COPY src ./src
RUN touch src/main.rs && cargo build --release --locked

# ==============================================================================
# Stage 2: Minimal hardened runtime image (Debian Bookworm matches builder glibc)
# ==============================================================================
FROM debian:bookworm-slim AS runtime

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 --system bridge \
    && useradd --uid 10001 --gid 10001 --system --no-create-home --shell /usr/sbin/nologin bridge

COPY --from=builder --chown=bridge:bridge /build/target/release/codex-tls-bridge /usr/local/bin/codex-tls-bridge

USER bridge:bridge
EXPOSE 8090
ENV BRIDGE_LISTEN_ADDR=0.0.0.0:8090

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD curl -fsS http://127.0.0.1:8090/health || exit 1

ENTRYPOINT ["/usr/local/bin/codex-tls-bridge"]
