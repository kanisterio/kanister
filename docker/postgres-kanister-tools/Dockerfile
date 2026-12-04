# We get tools from tools image
# Tools are not up to date in debian repos
ARG TOOLS_IMAGE
FROM ${TOOLS_IMAGE} AS tools_image

# Actual image base
FROM postgres:19-bookworm@sha256:f8b826440669ad283328d2ac8326682539eddd91867904ad5abf4ec19269d241

ENV DEBIAN_FRONTEND noninteractive

USER root

COPY docker/postgres-kanister-tools/requirements.txt requirements.txt

RUN apt-get update && apt-get -y install curl python3 groff less jq python3-pip python3-venv && \
    python3 -m venv /opt/venv && \
    /opt/venv/bin/pip install -r requirements.txt && \
    apt-get remove -y python3-setuptools python3-wheel && \
    apt-get clean

# Add virtual environment to PATH
ENV PATH="/opt/venv/bin:$PATH"

# Install restic to take backups
COPY --from=tools_image /usr/local/bin/restic /usr/local/bin/restic
# Update gosu from recent version
COPY --from=tools_image /usr/local/bin/gosu /usr/local/bin/gosu

# Install kando
COPY --from=tools_image /usr/local/bin/kando /usr/local/bin/kando

CMD ["tail", "-f", "/dev/null"]
