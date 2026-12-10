# Builder for the cgo build (ODBC and DuckDB). AlmaLinux 8 has glibc 2.28, so
# the binary runs on RHEL 8 and every newer distribution. gcc-toolset-13 links
# the libstdc++ symbols newer than the system one (DuckDB needs GCC 13) into the
# binary and takes the rest from the system libstdc++.so.6.
ARG GO_VERSION=1.27

FROM golang:${GO_VERSION} AS go

FROM almalinux:8

RUN dnf install -y gcc-toolset-13-gcc gcc-toolset-13-gcc-c++ unixODBC-devel \
    && dnf clean all

COPY --from=go /usr/local/go /usr/local/go

ENV PATH=/opt/rh/gcc-toolset-13/root/usr/bin:/usr/local/go/bin:$PATH
ENV GOTOOLCHAIN=local
