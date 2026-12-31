// Package mcpdiscovery publishes the local HTTP MCP listener for CLI clients.
package mcpdiscovery

import "go.kenn.io/kit/agentmcp"

const service = "kata-mcp"

// Publish advertises a bound listener until the caller runs the cleanup.
func Publish(directory, address, token, backendURL string) (func() error, error) {
	return (agentmcp.ListenerStore{Dir: directory, Service: service}).Publish(address, token, backendURL)
}

// List includes listeners whose PID belongs to another namespace.
func List(directory string) ([]agentmcp.Listener, error) {
	return (agentmcp.ListenerStore{Dir: directory, Service: service}).List()
}
