// Package mcpdiscovery publishes the local HTTP MCP listener for CLI clients.
package mcpdiscovery

import (
	"path/filepath"

	"go.kenn.io/kata/internal/daemonruntime"
	"go.kenn.io/kit/agentmcp"
	kitdaemon "go.kenn.io/kit/daemon"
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
	store := kitdaemon.RuntimeStore{Dir: dir, Prefix: "mcp"}
	endpoints := make([]Endpoint, 0, len(listeners))
	for _, listener := range listeners {
		// Only the record has the publication time Kata needs to detect
		// PID reuse when a local listener lacks a verifiable identity.
		if !listener.PIDUnchecked {
			path, err := store.Path(listener.PID)
			if err != nil {
				return nil, err
			}
			rec, err := store.Read(path)
			if err != nil || rec.Service != service || rec.Metadata["url"] != listener.URL ||
				rec.Metadata["token_path"] != listener.TokenPath || !daemonruntime.RuntimeProcessAlive(rec) {
				continue
			}
		}
		endpoints = append(endpoints, Endpoint{Listener: listener, Unchecked: listener.PIDUnchecked})
	}
	return endpoints, nil
}
