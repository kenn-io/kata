package main

import (
	"errors"
	"net/http"

	"go.kenn.io/kata/internal/cron"
	kataclient "go.kenn.io/kata/pkg/client"
)

// cronBundleResponseLimit bounds one daemon HTTP response so record metadata
// fits alongside a maximum-sized bundle without allowing unbounded reads.
var cronBundleResponseLimit = 2 * cron.BundleLimit

var errCronBundleRedirect = errors.New("cron bundle requests do not accept redirects")

func newCronBundleDaemon(a daemonAPI) (cron.BundleDaemon, error) {
	httpClient := *a.client
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return errCronBundleRedirect }
	client, err := kataclient.NewWithHTTPClient(a.baseURL, &httpClient)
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
		return externalCLIResponseError(e.Status, e.Body, e)
	}
	return err
}
