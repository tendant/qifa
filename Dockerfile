# The qifa release as a container image (wang/qifa), for running deploys
# from CI or another container. It holds the release binary itself, so
# `make dist` comes first. Pushing to Docker Hub is manual, with the
# published release's binaries: scripts/docker-release.sh vX.Y.Z from a
# machine logged in as wang, or the Docker Image workflow (docker.yml).
#
#   make dist VERSION=v0.10.1 && docker build -t qifa .
#   docker run --rm -v "$PWD":/work -v ~/.ssh:/root/.ssh:ro qifa status
#
# Besides qifa: git (repo builds and dirty checks), openssh-client (git over
# SSH), sops and age (env.secret_command). No docker CLI, so builder: local
# doesn't work here; per_target builds and pulled images do.
FROM alpine:3.22
ARG TARGETARCH
RUN apk add --no-cache ca-certificates git openssh-client sops age
COPY --chmod=0755 dist/qifa-linux-${TARGETARCH} /usr/local/bin/qifa
WORKDIR /work
ENTRYPOINT ["/usr/local/bin/qifa"]
CMD ["--help"]
