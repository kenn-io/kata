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
	"go.kenn.io/kata/pkg/client/generated"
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

func federationValue(value *string, fallback string) string {
	if value == nil {
		return fallback
	}
	return cmp.Or(*value, fallback)
}

func federationStatus(r generated.ProjectOut) (role, state, lastSync string) {
	s := r.Federation
	if s == nil {
		return federationUnavailable, federationUnavailable, federationUnavailable
	}
	lastSync = "never"
	if s.LastSuccessfulSyncAt != nil {
		lastSync = s.LastSuccessfulSyncAt.Format(time.RFC3339Nano)
	} else if s.Role == api.ProjectFederationRoleRoot {
		lastSync = "n/a"
	}
	return cmp.Or(string(s.Role), federationUnknown), cmp.Or(string(s.ConnectionState), federationUnknown), lastSync
}

func projectFederationAgentFields(r generated.ProjectOut) []agentField {
	role, state, lastSync := federationStatus(r)
	absent := federationNone
	if r.Federation == nil {
		absent = federationUnavailable
	}
	catalogStatus, catalog, root := absent, absent, absent
	upstreamUID, instance := absent, absent
	var upstreamName *string
	if s := r.Federation; s != nil {
		if s.Role == api.ProjectFederationRoleRoot {
			root = federationValue(s.RootAuthorityUID, federationWithheld)
		} else if u := s.Upstream; u != nil {
			root = federationValue(s.RootAuthorityUID, federationUnknown)
			instance = federationValue(u.InstanceUID, federationUnknown)
			upstreamUID = federationValue(u.ProjectUID, federationUnknown)
			upstreamName = u.ProjectName
			catalogStatus, catalog = cmp.Or(string(u.Catalog.Status), federationUnknown), federationUnknown
			switch catalogStatus {
			case api.ProjectFederationCatalogKnown:
				catalog = federationValue(u.Catalog.Name, federationUnknown)
			case api.ProjectFederationCatalogUnconfigured:
				catalog = federationNone
			case api.ProjectFederationCatalogWithheld:
				catalog = federationWithheld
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
		agentOptionalRowField("upstream_project", upstreamName),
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

func projectFederationGroup(r generated.ProjectOut) federationGroup {
	if r.Federation == nil {
		return federationGroup{5, "summary unavailable"}
	}
	u := r.Federation.Upstream
	if u == nil {
		return federationGroup{1, "standalone and root"}
	}
	switch u.Catalog.Status {
	case api.ProjectFederationCatalogKnown:
		if name := federationValue(u.Catalog.Name, ""); name != "" {
			return federationGroup{0, fmt.Sprintf("catalog %q", name)}
		}
	case api.ProjectFederationCatalogUnconfigured:
		return federationGroup{2, "catalog unconfigured"}
	case api.ProjectFederationCatalogWithheld:
		return federationGroup{4, "catalog withheld"}
	}
	return federationGroup{3, "catalog unknown"}
}

func writeProjectsFederation(w io.Writer, rows []generated.ProjectOut) error {
	slices.SortFunc(rows, func(a, b generated.ProjectOut) int {
		x, y := projectFederationGroup(a), projectFederationGroup(b)
		return cmp.Or(
			cmp.Compare(x.order, y.order),
			cmp.Compare(x.heading, y.heading),
			cmp.Compare(a.Name, b.Name),
			cmp.Compare(a.UID, b.UID),
		)
	})
	var previous federationGroup
	for i, row := range rows {
		group := projectFederationGroup(row)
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

func writeProjectFederationRow(w io.Writer, r generated.ProjectOut) error {
	s := r.Federation
	role, state, lastSync := federationStatus(r)
	if _, err := fmt.Fprintf(w, "  %d  %s  uid=%s  role=%s  state=%s  last_sync=%s\n",
		r.ID, textsafe.Line(r.Name), textsafe.Line(r.UID), textsafe.Line(role), textsafe.Line(state),
		lastSync); err != nil {
		return err
	}
	if s == nil {
		return nil
	}
	var details []string
	add := func(key string, value *string) {
		if value != nil && *value != "" {
			details = append(details, key+"="+textsafe.Line(*value))
		}
	}
	if u := s.Upstream; u != nil {
		add("upstream_project", u.ProjectName)
		add("upstream_project_uid", u.ProjectUID)
		add("upstream_instance_uid", u.InstanceUID)
	}
	add("root_authority", s.RootAuthorityUID)
	if len(details) == 0 {
		return nil
	}
	_, err := fmt.Fprintf(w, "      %s\n", strings.Join(details, "  "))
	return err
}
