FROM --platform=$BUILDPLATFORM public.ecr.aws/docker/library/golang:1.26 AS builder

WORKDIR /go/src/github.com/mongodb/mongodb-kubernetes/

COPY go.mod go.sum ./

RUN go mod download

COPY mongodb-community-operator/cmd/reporter ./mongodb-community-operator/cmd/reporter
COPY mongodb-community-operator/pkg/reporter ./mongodb-community-operator/pkg/reporter
COPY mongodb-community-operator/pkg/readiness/health ./mongodb-community-operator/pkg/readiness/health

ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -a -o /data/mongodb-reporter ./mongodb-community-operator/cmd/reporter

FROM registry.access.redhat.com/ubi9/ubi-minimal

COPY --from=builder /data/mongodb-reporter /usr/local/bin/mongodb-reporter

# Same user as the agent image, so the reporter can read the health status file the agent writes when the
# operator does not set the Pod's security context.
USER 2000

ENTRYPOINT ["/usr/local/bin/mongodb-reporter"]
