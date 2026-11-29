package main

import (
	"context"
	"encoding/json/v2"
	"errors"

	"go.kenn.io/kata/internal/cronhistory"
	"go.kenn.io/kata/internal/db"
	kataclient "go.kenn.io/kata/pkg/client"
	"go.kenn.io/kata/pkg/client/generated"
)

func (o cronCLIOptions) callHistory(ctx context.Context, client *kataclient.Client, projectID int64) ([]byte, error) {
	raw, err := o.historyPage(ctx, client, projectID, o.limit, o.beforeEventUID)
	if err != nil || !o.diff {
		return raw, err
	}
	var page db.CronVersionPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, err
	}
	enriched, err := cronhistory.Diff(ctx, page, o.resource == "job", func(ctx context.Context, cursor string) (db.CronVersionPage, error) {
		raw, err := o.historyPage(ctx, client, projectID, 1, cursor)
		if err != nil {
			return db.CronVersionPage{}, err
		}
		var result db.CronVersionPage
		err = json.Unmarshal(raw, &result)
		return result, err
	})
	if errors.Is(err, cronhistory.ErrChanged) {
		return nil, &cliError{Message: err.Error(), Kind: kindInternal, ExitCode: ExitInternal}
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(enriched)
}

func (o cronCLIOptions) historyPage(ctx context.Context, client *kataclient.Client, projectID, limit int64, before string) ([]byte, error) {
	if o.resource == "job" {
		response, err := client.ListCronJobVersionsWithResponse(ctx, &generated.ListCronJobVersionsRequestOptions{PathParams: &generated.ListCronJobVersionsPath{ProjectID: projectID, CronUID: o.identity}, Query: &generated.ListCronJobVersionsQuery{Limit: &limit, BeforeEventUID: &before}})
		if response == nil {
			return nil, externalCLITransportError(response, err)
		}
		return cronHistoryResponse(response.StatusCode, response.Body, err)
	}
	response, err := client.ListCronWorkflowVersionsWithResponse(ctx, &generated.ListCronWorkflowVersionsRequestOptions{PathParams: &generated.ListCronWorkflowVersionsPath{ProjectID: projectID, CronUID: o.identity}, Query: &generated.ListCronWorkflowVersionsQuery{Limit: &limit, BeforeEventUID: &before}})
	if response == nil {
		return nil, externalCLITransportError(response, err)
	}
	return cronHistoryResponse(response.StatusCode, response.Body, err)
}

func cronHistoryResponse(status int, raw []byte, err error) ([]byte, error) {
	return cronCLIResponse(status, raw, err)
}
