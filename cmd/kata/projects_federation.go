package main

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/api"
	"go.kenn.io/kata/internal/textsafe"
)

const projectsFederationFooter = "This daemon reports locally recorded state. No live checks or global inventory. " +
	"Run kata federation status --project <name> for details. Owners can run kata federation bridge status --project <name>."

// Agent and human sentinels. They keep an unavailable value distinct from an
// empty one.
const (
	federationNone        = "none"
	federationUnknown     = "unknown"
	federationWithheld    = "withheld"
	federationUnavailable = "unavailable"
)

type projectListRow struct {
	ID         int64                            `json:"id"`
	UID        string                           `json:"uid"`
	Name       string                           `json:"name"`
	Stats      *api.ProjectStatsOut             `json:"stats"`
	Federation *api.ProjectFederationSummaryOut `json:"federation"`
}

func (r projectListRow) federationStatus() (role, state, lastSync string) {
	s := r.Federation
	if s == nil {
		return federationUnavailable, federationUnavailable, federationUnavailable
	}
	lastSync = "never"
	if s.LastSuccessfulSyncAt != nil {
		lastSync = s.LastSuccessfulSyncAt.Format(time.RFC3339Nano)
	}
	return cmp.Or(s.Role, federationUnknown), cmp.Or(s.ConnectionState, federationUnknown), lastSync
}

// agentFields are the federation columns appended to the existing agent row.
func (r projectListRow) agentFields() []agentField {
	role, state, lastSync := r.federationStatus()
	absent := federationNone
	if r.Federation == nil {
		absent = federationUnavailable
	}
	catalogStatus, catalog, root := absent, absent, absent
	upstreamUID, upstreamName, instance := absent, absent, absent
	if s := r.Federation; s != nil {
		root = cmp.Or(s.RootAuthorityUID, federationNone)
		if u := s.Upstream; u != nil {
			root = cmp.Or(s.RootAuthorityUID, federationUnknown)
			instance = cmp.Or(u.InstanceUID, federationUnknown)
			upstreamUID = cmp.Or(u.ProjectUID, federationUnknown)
			upstreamName = cmp.Or(u.ProjectName, federationUnknown)
			catalogStatus = cmp.Or(u.Catalog.Status, federationUnknown)
			switch catalogStatus {
			case api.ProjectFederationCatalogKnown:
				catalog = cmp.Or(u.Catalog.Name, federationUnknown)
			case api.ProjectFederationCatalogUnconfigured:
				catalog = federationNone
			case api.ProjectFederationCatalogWithheld:
				catalog, upstreamName = federationWithheld, federationWithheld
			default:
				catalog = federationUnknown
			}
		}
	}
	return []agentField{
		agentRowField("uid", r.UID),
		agentRowField("role", role),
		agentRowField("state", state),
		agentRowField("catalog_status", catalogStatus),
		agentRowField("catalog", catalog),
		agentRowField("upstream_project_uid", upstreamUID),
		agentRowField("upstream_project", upstreamName),
		agentRowField("upstream_instance_uid", instance),
		agentRowField("root_authority", root),
		agentRowField("last_sync", lastSync),
	}
}

// Sort named catalogs first. Keep missing and restricted information in
// separate groups even when a real catalog happens to share a label.
type federationGroup struct {
	order   int
	heading string
}

func (r projectListRow) group() federationGroup {
	if r.Federation == nil {
		return federationGroup{5, "summary unavailable"}
	}
	u := r.Federation.Upstream
	if u == nil {
		return federationGroup{1, "standalone and root"}
	}
	switch u.Catalog.Status {
	case api.ProjectFederationCatalogKnown:
		if u.Catalog.Name != "" {
			return federationGroup{0, "catalog " + u.Catalog.Name}
		}
	case api.ProjectFederationCatalogUnconfigured:
		return federationGroup{2, "catalog unconfigured"}
	case api.ProjectFederationCatalogWithheld:
		return federationGroup{4, "catalog withheld"}
	}
	return federationGroup{3, "catalog unknown"}
}

func writeProjectsFederation(w io.Writer, rows []projectListRow) error {
	slices.SortFunc(rows, func(a, b projectListRow) int {
		x, y := a.group(), b.group()
		return cmp.Or(
			cmp.Compare(x.order, y.order),
			cmp.Compare(x.heading, y.heading),
			cmp.Compare(a.Name, b.Name),
			cmp.Compare(a.UID, b.UID),
		)
	})
	var previous federationGroup
	for i, row := range rows {
		group := row.group()
		if i == 0 || group != previous {
			if i > 0 {
				if _, err := fmt.Fprintln(w); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprintf(w, "%s:\n", textsafe.Line(group.heading)); err != nil {
				return err
			}
			previous = group
		}
		if err := writeProjectFederationRow(w, row); err != nil {
			return err
		}
	}
	if len(rows) > 0 {
		if _, err := fmt.Fprintln(w); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(w, projectsFederationFooter)
	return err
}

func writeProjectFederationRow(w io.Writer, r projectListRow) error {
	s := r.Federation
	role, state, lastSync := r.federationStatus()
	if _, err := fmt.Fprintf(w, "  %d  %s  uid=%s  role=%s  state=%s  last_sync=%s\n",
		r.ID, textsafe.Line(r.Name), textsafe.Line(r.UID), textsafe.Line(role), textsafe.Line(state),
		lastSync); err != nil {
		return err
	}
	if s == nil {
		return nil
	}
	var details []string
	if s.Upstream != nil {
		if s.Upstream.ProjectName != "" {
			details = append(details, "upstream_project="+textsafe.Line(s.Upstream.ProjectName))
		}
		if s.Upstream.ProjectUID != "" {
			details = append(details, "upstream_project_uid="+textsafe.Line(s.Upstream.ProjectUID))
		}
		if s.Upstream.InstanceUID != "" {
			details = append(details, "upstream_instance_uid="+textsafe.Line(s.Upstream.InstanceUID))
		}
	}
	if s.RootAuthorityUID != "" {
		details = append(details, "root_authority="+textsafe.Line(s.RootAuthorityUID))
	}
	if len(details) == 0 {
		return nil
	}
	_, err := fmt.Fprintf(w, "      %s\n", strings.Join(details, "  "))
	return err
}
