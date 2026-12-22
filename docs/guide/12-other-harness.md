# From another harness

## 12. From another harness

[Back to the guide](../GUIDE.md) · [Previous: The foreman's harness](11-foreman-harness.md) · [Next: Configuration reference](13-configuration.md)

The conversation with the foreman — `brigada attach` and `brigada ask` — is section 2. This section is about another harness acting for you without hosting the foreman.

`brigada mcp --client` is an MCP server over stdio for exactly that. It offers `ask_foreman` (`text`, and `repo_url` when the engine knows several projects), `status` and `history`; no tool approves anything. Register it with, for example:

```sh
claude mcp add --scope user --transport stdio brigada -- brigada mcp --client
codex mcp add brigada -- brigada mcp --client
```

A non-default state directory or config file goes after `mcp` in the launched command. That harness acts with the client token as you, never as a foreman. `brigada` must be on its `PATH`.

[Back to the guide](../GUIDE.md) · [Previous: The foreman's harness](11-foreman-harness.md) · [Next: Configuration reference](13-configuration.md)
