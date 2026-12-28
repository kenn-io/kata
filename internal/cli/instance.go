package cli

import (
	"context"
	"encoding/json/v2"
	"net/http"

	kataclient "go.kenn.io/kata/pkg/client"
)

// InstanceStatusForCLI is the daemon instance and the caller that it
// authenticated.
type InstanceStatusForCLI struct {
	InstanceUID string `json:"instance_uid"`
	Auth        struct {
		Kind  string `json:"kind"`
		Actor string `json:"actor"`
	} `json:"auth"`
}

// GetInstanceStatus reads the instance status into out.
func GetInstanceStatus(ctx context.Context, client *http.Client, baseURL string, out any) error {
	apiClient, err := kataclient.NewWithHTTPClient(baseURL, client)
	if err != nil {
		return err
	}
	response, callErr := apiClient.InstanceWithResponse(ctx)
	if response == nil {
		return ExternalCLITransportError(response, callErr)
	}
	if err := ExternalCLIResponseError(response.StatusCode, response.Body, callErr); err != nil {
		return err
	}
	return json.Unmarshal(response.Body, out)
}
