---
description: HyperBot workspace engineering guardrails for dependency selection and architecture boundaries.
---

# HyperBot Engineering Rules

## 1. Prefer Mature Open-Source Libraries Over Hand-Rolling

- Before implementing external platform integrations, protocol clients (e.g., IM bots,
  WebSocket/Stream transports, OpenAPI clients), or common infrastructure utilities,
  evaluate mature, actively maintained official or mainstream Go SDKs first.
- Wrap chosen SDKs behind thin internal interfaces (e.g., `service/adapter/im.Channel`)
  instead of hand-rolling full protocol implementations and carrying long-term API
  maintenance cost inside this repository.
- Only fall back to minimal custom code when no maintained SDK exists, a specific
  endpoint is missing from the official SDK, or architectural boundaries require pure
  stdlib (such as `service/api` and `service/fsutil`); state the reason explicitly first.
