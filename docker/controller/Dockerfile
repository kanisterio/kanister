FROM registry.access.redhat.com/ubi9/ubi-minimal:9.9@sha256:66d1fdeeb28ccb47a769750494fddba2b23ddbca7dc3958f67ede3ff1d501b3d

LABEL maintainer="Kanister maintainers<kanister.maintainers@veeam.com>"

RUN microdnf -y update openssl-libs

ADD controller /controller
ENTRYPOINT ["/controller"]
