FROM couchbase:enterprise-8.0.5@sha256:6ee462e0940817c3dfcb42a0d0145165651036517f307b4d5c01a400bddca890

LABEL maintainer="Kanister maintainers<kanister.maintainers@veeam.com>"

# Install Kanister tools
RUN apt-get update && apt-get install libdigest-sha-perl -y
RUN curl https://raw.githubusercontent.com/kanisterio/kanister/master/scripts/get.sh | bash
