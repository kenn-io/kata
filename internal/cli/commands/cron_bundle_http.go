package commands

import (
	"errors"
	"net/http"

	"go.kenn.io/kata/internal/cli"
	"go.kenn.io/kata/internal/cron"
	kataclient "go.kenn.io/kata/pkg/client"
)

// cronBundleResponseLimit bounds one daemon HTTP response so record metadata
// fits alongside a maximum-sized bundle without allowing unbounded reads.
var cronBundleResponseLimit = 2 * cron.BundleLimit

var errCronBundleRedirect = errors.New("cron bundle requests do not accept redirects")

func newCronBundleDaemon(a cli.DaemonAPI) (cron.BundleDaemon, error) {
	httpClient := *a.Client
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return errCronBundleRedirect }
	client, err := kataclient.NewWithHTTPClient(a.BaseURL, &httpClient)
	if err != nil {
		return nil, err
	}
	return cron.NewBundleDaemon(client.WithResponseLimit(int64(cronBundleResponseLimit)).Client), nil
}

func cronBundleCLIError(err error) error {
	if errors.Is(err, kataclient.ErrResponseTooLarge) {
		return cronCLIValidation("cron bundle response exceeds size limit")
	}
	if errors.Is(err, errCronBundleRedirect) {
		return cronCLIValidation(errCronBundleRedirect.Error())
	}
	if e, ok := errors.AsType[*cron.BundleValidationError](err); ok {
		return cronCLIValidation(e.Message)
	}
	if e, ok := errors.AsType[*cron.BundleResponseError](err); ok {
		return cli.ExternalCLIResponseError(e.Status, e.Body, e)
	}
	return err
}
