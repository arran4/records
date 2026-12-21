---
title: Getting started
weight: 10
---

# Getting started

## Install

Download the binary for your operating system and architecture from [GitHub Releases](https://github.com/arran4/records/releases). Records publishes Linux, macOS and Windows builds for x86-64 and ARM64. Extract the archive and put the binary on your path, or run it from its extracted directory.

Docker users can instead use the published `ghcr.io/arran4/records` image. See [installation and reverse proxy setup](setup.md#optional-docker-compose-deployment-example) for a persistent deployment.

## Explore without real data

Run the bundled demonstration:

```sh
records scenario serve
```

Open the loopback URL printed by the command and sign in with the disposable credentials printed there. You should see sample receipts and records. Do not upload real documents into this temporary instance; its temporary directory is cleaned up on shutdown.

If its default port is already occupied, choose another using `records scenario serve --listen 127.0.0.1:8081`.

## Keep your own records

For a native runtime:

```sh
records serve --listen 127.0.0.1:8080
```

Open http://127.0.0.1:8080, create your first account, then try uploading a receipt. Records stores persistent data under `./data` by default. See [configuration](configuration.md) to choose a different storage location.

Next: [receipt and expense workflows](workflows.md) or [connect an assistant](connections.md).
