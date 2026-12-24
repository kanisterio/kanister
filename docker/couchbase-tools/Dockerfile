FROM couchbase:enterprise-8.0.4@sha256:c653d52fcfff0d0be71e98ce0f53713013be918645b28644e17279d5dfc6bff8

LABEL maintainer="Kanister maintainers<kanister.maintainers@veeam.com>"

# Install Kanister tools
RUN apt-get update && apt-get install libdigest-sha-perl -y
RUN curl https://raw.githubusercontent.com/kanisterio/kanister/master/scripts/get.sh | bash
