// The text that connects each app to this server with a new token.
export function agentSetup(url, token) {
  const authorization = `Bearer ${token}`;
  return {
    claude: {
      where: 'Run this in a terminal.',
      text: `claude mcp add --transport http filemonk ${url} --header "Authorization: ${authorization}"`,
    },
    codex: {
      where: 'Add this to ~/.codex/config.toml.',
      text: `[mcp_servers.filemonk]\nurl = "${url}"\nhttp_headers = { Authorization = "${authorization}" }`,
    },
    cursor: {
      where: 'Add this to ~/.cursor/mcp.json.',
      text: JSON.stringify({ mcpServers: { filemonk: { url, headers: { Authorization: authorization } } } }, null, 2),
    },
  };
}
