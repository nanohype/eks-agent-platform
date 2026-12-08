---
'@eks-agent/core': minor
---

`ModelRouteSpec` carries `task`, `'chat'` or `'embeddings'` and `'chat'` by default, exported as `RouteTask`. It decides where the gateway puts a route's guardrail, and an embeddings route carries none.

**Breaking:** `GuardrailRef` names a numbered `version`, 1 to 99999999, beside the guardrail's `name`, and a ref without one no longer parses: the working draft cannot be named.
