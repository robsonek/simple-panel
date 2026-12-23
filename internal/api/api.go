// Package api is the contract between the web process ("serve") and the root
// agent ("agent"): what both sides must agree on, and nothing that only one of
// them needs. Package rpc transports it.
package api

const (
	// SocketPath is where the agent listens unless told otherwise.
	SocketPath = "/run/simple-panel/agent.sock"

	// PanelUser is the system user that serve runs as, the only one the agent
	// answers.
	PanelUser = "simple-panel"
)
