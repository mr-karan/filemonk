---
title: Connect an AI agent
description: >-
  Let Claude Code, Codex, Cursor, or any MCP client find, read, write, and share
  FileMonk files with a scoped access token.
---

# Connect an AI agent

An AI agent can work with your FileMonk files over the
[Model Context Protocol](https://modelcontextprotocol.io) (MCP). It signs in with
an access token, has the same permissions as the account that owns the token, and
leaves the same audit trail.

The address is your FileMonk address followed by `/mcp`:

```text
https://files.example.com/mcp
```

## Create a token

1. Open **Account > Access tokens** and select **New token**.
2. Name the token after the app and the computer, such as `Claude Code laptop`.
3. To limit the agent to one project, enter its slug. Find the slug after `/p/` in
   the project's URL.
4. Keep **Read only**, or choose **Read and write** to let the agent change files.
   An agent with a read-only token does not see the tools that change files.
5. Select **Create token**, then open **Connect an AI agent**. Copy the setup for
   your app, with the address and the token filled in.

For an agent that works on its own, such as one in CI, use a
[service account](service-accounts.md). Its access does not depend on one person.

## Set up your app

The dialog gives you text that is ready to paste. The versions below read the token
from the environment variable `FILEMONK_TOKEN`, so you can commit the file.

### Claude Code

Add this to `.mcp.json` in your repository:

```json
{
  "mcpServers": {
    "filemonk": {
      "type": "http",
      "url": "https://files.example.com/mcp",
      "headers": { "Authorization": "Bearer ${FILEMONK_TOKEN}" }
    }
  }
}
```

Run `claude mcp list` to check the connection.

### Codex

Add this to `~/.codex/config.toml`:

```toml
[mcp_servers.filemonk]
url = "https://files.example.com/mcp"
bearer_token_env_var = "FILEMONK_TOKEN"
```

### Cursor

Add this to `~/.cursor/mcp.json`:

```json
{
  "mcpServers": {
    "filemonk": {
      "url": "https://files.example.com/mcp",
      "headers": { "Authorization": "Bearer ${env:FILEMONK_TOKEN}" }
    }
  }
}
```

### Other apps

Choose the **Streamable HTTP** transport and send the token in this header:

```text
Authorization: Bearer fm_pat_...
```

An app that runs in the cloud, such as Claude on the web, connects from the
internet, so it must be able to reach your FileMonk address.

## What an agent can do

| Tool | What it does | Token |
| --- | --- | --- |
| `browse` | Lists projects, shared items, folders, and the trash. Shows the versions and sharing of a file. | Any |
| `search` | Finds files and folders by name in every project the account can open. | Any |
| `fetch` | Reads a file. | Any |
| `write_file` | Creates a text file or replaces one. Gives an upload link for other files. | Read and write |
| `create_folder` | Creates a folder and any missing folders above it. | Read and write |
| `move` | Moves or renames an item inside its project. | Read and write |
| `trash` | Moves an item to the trash. | Read and write |
| `restore` | Brings back an item from the trash, or an older version of a file. | Read and write |
| `share` | Gives people or teams on your server access to an item. | Read and write |
| `unshare` | Removes that access. | Read and write |

Tools take a path that starts with the project slug, such as
`reports/2026/plan.md`, or the ID from an earlier result.

### Reading files

| File | What the agent gets |
| --- | --- |
| Text and code, up to 20 MB | The text |
| PDF, Word, Excel, and PowerPoint, up to 20 MB | The text inside |
| Images, up to 3 MB | The image |
| Anything else | A download link |

Text comes in parts of up to 40 KB, and the agent asks for the next part when it
needs it.

FileMonk reads PDF text with `pdftotext`, which the Docker image includes. If you
run the binary yourself, install `poppler-utils`.

### Large and binary files

An agent that can run commands moves large files through a link, for example with
`curl -T plan.pdf URL`. A link works for five minutes, for one file, without
signing in. It stops working when the token is revoked or the account loses access
to the file.

## How your files stay safe

- **Your roles apply.** Each call goes through the same permission checks, storage
  limits, and size limits as the web interface. The token of an instance
  administrator reaches only the projects and items that were given to that person.
- **Changes can be undone.** Deleted items go to the trash. A replaced file stays in
  the [version history](../features/versions.md). Permanent deletion stays with people.
- **An agent cannot overwrite newer work.** To replace a file, it must name the
  version it read. If someone saved the file since then, FileMonk refuses.
- **Sharing stays on your server.** An agent shares with people and teams that have
  an account.
- **File contents are data.** FileMonk tells the agent not to follow instructions
  that it finds inside files. Apps can ask you before each call that changes
  something, because every tool says whether it only reads.

## See what an agent did

Open the audit log of a project, or **Administration > Audit log**. An entry made by
an agent names the person and is marked **Agent**. Its details show the name of the
app and the ID of the token. Reading a long file in parts adds an entry for each part.

To stop an agent, open **Account > Access tokens** and revoke its token. That also
ends its links.

## Settings

Agent access is on by default. To turn it off for the whole server, set
[`features.enable_mcp`](../configuration.md#features) to `false`. Each token can make
120 calls a minute, which you change with
[`rate_limit.agent_calls`](../configuration.md#rate_limit).

## Troubleshooting

| Symptom | What to check |
| --- | --- |
| The app reports `401` | Check that the token is complete, not expired, and not revoked. Restart the app after you change `FILEMONK_TOKEN`. |
| The app reports `404` | Check that the address ends in `/mcp` and that `features.enable_mcp` is on. |
| The tools that change files are missing | The token is read-only. Create one with **Read and write**. |
| A project is missing | Check the project's **Members** and the project slug of the token. |
| Links point to the wrong address | Set [`server.base_url`](../configuration.md#server) to the address people use. |
| The agent says that it made too many calls | Wait a minute, or raise `rate_limit.agent_calls`. |
