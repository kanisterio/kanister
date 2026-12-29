# The image has no shell and no libraries. It holds only what a backup job needs
# besides the image that the user chooses.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

ARG kando_version="test-version"
LABEL name="kando" \
    vendor="Kanister" \
    version="${kando_version}" \
    release="${kando_version}" \
    summary="Stores and reads the backups of Kanister job pods" \
    maintainer="Kanister maintainers<kanister.maintainers@veeam.com>" \
    description="kando, and kando-pipe to connect a backup command to it"

COPY LICENSE /licenses/LICENSE
COPY kando kando-pipe /

ENTRYPOINT ["/kando"]
