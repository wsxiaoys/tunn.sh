# tunn-load-gen — the load generator's image for the measured capacity table
# (docs/loadtest.md). Deliberately NOT the server image: it carries the node
# client, the generator and the harness — none of which the edge needs — plus
# openssh-client, which the node client shells out to (TUNN_SSH).
#
# The build context is the repo root, and the binaries come prebuilt from
# dist/ (`.dockerignore` admits exactly the three this COPYs), so the producer
# must have run:
#
#   make dist loadtest-dist
#   fly deploy -c .prod/fly.load-gen.toml --app tunn-load-gen --depot=false
#
# It runs on its own machine, next to the edge but never on it: the generator's
# CPU must not land in the number being measured.
FROM --platform=linux/amd64 alpine:3.22

# openssh-client is what `tunn connect` drives; ca-certificates is for the
# scratch Redis (TLS) and nothing else.
RUN apk add --no-cache openssh-client ca-certificates && \
    mkdir -p /run/load

COPY dist/tunn-linux-amd64 /usr/local/bin/tunn
COPY dist/loadgen-linux-amd64 /usr/local/bin/loadgen
COPY dist/loadtest-linux-amd64 /usr/local/bin/loadtest
COPY scripts/loadtest-fly/generator.sh /usr/local/bin/generator.sh

RUN chmod 0755 /usr/local/bin/tunn /usr/local/bin/loadgen /usr/local/bin/loadtest \
               /usr/local/bin/generator.sh

ENTRYPOINT ["/usr/local/bin/generator.sh"]
