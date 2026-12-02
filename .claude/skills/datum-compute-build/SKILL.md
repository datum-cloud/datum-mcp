---
name: datum-compute-build
description: Build and push a MicroVM image for a Datum Compute Workload with datumctl compute build. Use it whenever a workload on the microvm runtime class needs its image built from a Dockerfile.
---

# Building images for Datum Compute

Workloads on the microvm runtime class run images built for the MicroVM
runtime, which carry `os: datum` in their manifest platform. A plain
container image doesn't boot on microvm, and a MicroVM image doesn't run on
general-purpose, which takes ordinary container images.

## Follow datumctl and the Datum docs

`datumctl compute build` is the supported way to package MicroVM images for
Compute. A few internal names use terms like `unikraft-provider` and
`unikernel`. They don't mean Compute works like other platforms and tools
that use those terms, so always follow datumctl and the Datum docs.

## Build and push an image

When a Workload's image needs to be (re)built from a Dockerfile and pushed:

```bash
datumctl compute build --push --output <registry-ref> <build-context-dir>
```

`datumctl compute deploy --build --image=<registry-ref> ...` does the same
build-and-push as one step of a full `deploy`, when you're also changing the
Workload itself in the same command.

`datumctl compute build` takes the same Dockerfile and build context as a
normal container build, turns it into a MicroVM image, and pushes it
straight to the registry ref you give it.

## If the build fails looking for BuildKit

`datumctl compute build` needs a BuildKit backend and will say so plainly if
it can't find one:

```
could not connect to BuildKit: set BUILDKIT_HOST, start buildkitd, or enable Docker's BuildKit backend
```

Check for one before assuming none exists — `docker ps` may already show a
standalone `buildkitd` container (some environments keep one running for
exactly this purpose). If so, point the build at it:

```bash
BUILDKIT_HOST=tcp://127.0.0.1:<port> datumctl compute build --push --output <registry-ref> .
```

Otherwise, start one (`docker buildx create --use`, or run
`moby/buildkit` directly).

## After pushing: update the Workload, don't recreate it

An image's digest is a mutable field on an existing Workload — update
`spec.template.spec.runtime.sandbox.containers[].image` to the new digest
(`workloads` MCP tool / `datumctl compute deploy`'s own image-bump path) and
let it roll out, rather than deleting and recreating the Workload.

`runtime.class` (general-purpose vs. microvm) **is** immutable once set — if
the image's required runtime class is actually changing, not just its
digest, the Workload has to be deleted and recreated (or deployed under a new
name), not updated in place.

## Don't mistake a cold start for a failure

The first request to a fresh microvm instance after an image swap can take
several seconds to tens of seconds (snapshot boot), even while the Workload
and NetworkService already report `Ready`/healthy — that status reflects
control-plane state, not whether the edge has actually served a request yet.
Retry with a longer timeout, or check `alb_traffic_summary`/`alb_diagnose`
(if the `datum-mcp` ALB tools are available) for real traffic evidence,
before concluding the rollout is broken.
