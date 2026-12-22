---
name: status
description: Check the TreeDB connection, this session's identity and its live peers
disable-model-invocation: true
---

Report the TreeDB connection state in a few lines:

1. Load the TreeDB tools with ToolSearch if they are deferred, then call `list_repos` and `agent_activity(limit=10)`.
2. State whether the server answered, whether the current repository is indexed, and this session's `session_id` and `agent_id` from the session context.
3. List agents with current work: their lane, repository and any lease that overlaps this repository. If the reply has `omitted`, say how many were left out.
4. If a call failed, quote the error and name the configured server URL. Do not change any configuration.
