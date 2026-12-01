FROM registry.access.redhat.com/ubi9/ubi-minimal:9.9@sha256:6b3eee1cd23c2a045648e963546a733110a5d53f190bce03157eff172d633892

LABEL maintainer="Kanister maintainers<kanister.maintainers@veeam.com>"

RUN microdnf -y update openssl-libs

ADD controller /controller
ENTRYPOINT ["/controller"]
