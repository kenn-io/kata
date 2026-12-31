// Package mcpdiscovery publishes the local HTTP MCP listener for CLI clients.
package mcpdiscovery

import (
	"path/filepath"

	"go.kenn.io/kit/agentmcp"
)

const service = "kata-mcp"

// Endpoint includes the PID check result that kit omits from listener JSON.
type Endpoint struct {
	agentmcp.Listener
	Unchecked bool `json:"pid_unchecked,omitzero"`
}

// Publish advertises a bound listener until the caller runs the cleanup.
func Publish(directory, address, token, backendURL string) (func() error, error) {
	dir, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	return (agentmcp.ListenerStore{Dir: dir, Service: service}).Publish(address, token, backendURL)
}

// List includes listeners whose PID belongs to another namespace.
func List(directory string) ([]Endpoint, error) {
	dir, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	listeners, err := (agentmcp.ListenerStore{Dir: dir, Service: service}).List()
	if err != nil {
		return nil, err
	}
	endpoints := make([]Endpoint, 0, len(listeners))
	for _, listener := range listeners {
		endpoints = append(endpoints, Endpoint{Listener: listener, Unchecked: listener.PIDUnchecked})
	}
	return endpoints, nil
}
