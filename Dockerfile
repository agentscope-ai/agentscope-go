# Reference multi-stage build for an agentscope-go service.
#
# agentscope-go is a library; this builds one of the runnable examples so the
# image is a concrete, deployable reference. Override the target with:
#   docker build --build-arg EXAMPLE=agent_service -t agentscope-go .
#
# The final image is distroless and runs as a non-root user.

FROM golang:1.27@sha256:5f1b98fa02fe396ebce2a0227a0e08309e11792915b9dd2e1f71053d7e7e6666 AS build
WORKDIR /src

# Cache module downloads.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG EXAMPLE=agent_service
# Static, stripped binary.
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/app ./examples/${EXAMPLE}

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
WORKDIR /
COPY --from=build /out/app /app
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/app"]
