package main

import (
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/pkg/federationprovider"
	"os"
	"time"
)

// The external fixture accepts only the saved request after the daemon has
// durably marked its connection as leaving.
func main() {
	if os.Getenv("KATA_TEST_LEAVE_PROVIDER") != "1" {
		return
	}
	r, err := federationprovider.DecodeRequest(os.Stdin)
	if err != nil || (r.Operation != "release" && r.Operation != "confirm_ended") {
		os.Exit(2)
	}
	if r.Operation == "confirm_ended" && os.Getenv("KATA_TEST_CONFIRM_DELAY") != "" {
		delay, err := time.ParseDuration(os.Getenv("KATA_TEST_CONFIRM_DELAY"))
		if err != nil {
			os.Exit(2)
		}
		time.Sleep(delay)
	}
	if path := os.Getenv("KATA_TEST_LEAVE_LOG"); path != "" {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			os.Exit(2)
		}
		if _, err = f.WriteString(r.Operation + "\n"); err != nil {
			os.Exit(2)
		}
		if f.Close() != nil {
			os.Exit(2)
		}
	}
	entries, err := config.ReadFederationCredentials()
	if err != nil {
		os.Exit(2)
	}
	for _, c := range entries.Projects {
		if c.Provider != nil && c.Provider.RequestID == r.RequestID && (r.Operation == "confirm_ended" || c.LeavePending) {
			decision := os.Getenv("KATA_TEST_LEAVE_DECISION")
			if r.Operation == "confirm_ended" {
				decision = os.Getenv("KATA_TEST_CONFIRM_DECISION")
			}
			err := federationprovider.WriteResponse(os.Stdout, r, federationprovider.Response{
				Version: 1, Operation: r.Operation, RequestID: r.RequestID,
				Status: federationprovider.Status(decision),
			})
			if err == nil {
				os.Exit(0)
			}
		}
	}
	os.Exit(2)
}
