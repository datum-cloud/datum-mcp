package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/datum-cloud/datum-mcp/internal/api"
	"github.com/datum-cloud/datum-mcp/internal/auth"
	"github.com/datum-cloud/datum-mcp/internal/org"
	"github.com/datum-cloud/datum-mcp/internal/project"
	"github.com/datum-cloud/datum-mcp/internal/version"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

type Action string

const (
	ActionList   Action = "list"
	ActionGet    Action = "get"
	ActionCreate Action = "create"
	ActionUpdate Action = "update"
	ActionDelete Action = "delete"
)

// ListParams is embedded in every tool input that supports a 'list' action.
// All fields are ignored for other actions.
type ListParams struct {
	Limit         int64  `json:"limit,omitempty" jsonschema:"Max items to return (list only); default 100, max 500."`
	Continue      string `json:"continue,omitempty" jsonschema:"Continuation token from a previous list response, for the next page (list only)."`
	LabelSelector string `json:"labelSelector,omitempty" jsonschema:"kubectl-style label selector, e.g. 'team=edge,env!=prod' (list only)."`
	FieldSelector string `json:"fieldSelector,omitempty" jsonschema:"kubectl-style field selector, e.g. 'metadata.name=foo' (list only; only resource-registered fields are supported)."`
}

func (p ListParams) toAPIOptions() api.ListOptions {
	return api.ListOptions{
		Limit:         p.Limit,
		Continue:      p.Continue,
		LabelSelector: p.LabelSelector,
		FieldSelector: p.FieldSelector,
	}
}

// listEnvelope is the standard shape every 'list' action returns.
func listEnvelope(list *unstructured.UnstructuredList) map[string]any {
	return map[string]any{
		"items":    api.CleanList(list),
		"count":    len(list.Items),
		"continue": list.GetContinue(),
	}
}

// RoutedInput is the shared input shape for every CRD-backed CRUD tool.
type RoutedInput struct {
	// Optional per-request project override; if empty, uses the active project.
	Project string `json:"project,omitempty" jsonschema:"Optional project id; overrides the active project."`
	// Org applies to organization-scoped kinds only (crudResource.OrgScoped);
	// every other tool's schema leaves it out.
	Org string `json:"org,omitempty" jsonschema:"Optional organization id, for organization-scoped kinds (billing) only; overrides the active organization."`
	// Action: one of list|get|create|update|delete (or list|get for read-only resources).
	Action Action `json:"action" jsonschema:"The operation to perform."`
	// ID required for get/update/delete
	ID string `json:"id,omitempty" jsonschema:"Resource name; required for get/update/delete."`
	// Body is the request payload for create/update
	Body map[string]any `json:"body,omitempty" jsonschema:"Resource manifest, e.g. {\"metadata\":{...},\"spec\":{...}}; required for create. For update, body.spec is deep-merged into the existing spec field-by-field: a null field deletes it, nested objects merge recursively, and arrays/scalars replace wholesale — omitted fields are left untouched."`
	ListParams
	// DryRun validates create/update/delete server-side without persisting the change.
	DryRun bool `json:"dryRun,omitempty" jsonschema:"If true (create/update/delete only), validates without persisting; response shows what would happen."`
	// ResourceVersion, for update/delete only: enables optimistic concurrency.
	ResourceVersion string `json:"resourceVersion,omitempty" jsonschema:"For update/delete only: resourceVersion from a prior get; a stale value fails instead of overwriting."`
}

type APIInfoInput struct {
	Project string `json:"project,omitempty" jsonschema:"Optional project id; overrides the active project."`
	Group   string `json:"group,omitempty" jsonschema:"API group, e.g. 'networking.datumapis.com'; required for action=get."`
	Version string `json:"version,omitempty" jsonschema:"API version, e.g. 'v1alpha'; required for action=get."`
	Kind    string `json:"kind,omitempty" jsonschema:"Resource Kind, e.g. 'Domain'; required for action=get."`
	Action  string `json:"action,omitempty" jsonschema:"One of list|get."`
	Detail  string `json:"detail,omitempty" jsonschema:"For action=get: 'structure' returns a condensed shape (types/properties/required) instead of the full OpenAPI schema. Default: full."`
}

type ProjectsInput struct {
	Action string         `json:"action" jsonschema:"One of list|get|set|create."`
	Org    string         `json:"org,omitempty" jsonschema:"Optional organization id; defaults to DATUM_ORG env or the active organization."`
	Body   map[string]any `json:"body,omitempty" jsonschema:"For action=set: {\"name\": \"<project-id>\"}. For action=create: a Project manifest."`
	ListParams
	// DryRun applies to action=create only.
	DryRun bool `json:"dryRun,omitempty" jsonschema:"For action=create only: validate without persisting."`
}

type OrgMembershipsInput struct {
	Action string `json:"action" jsonschema:"One of list|get|set."`
	Name   string `json:"name,omitempty" jsonschema:"Organization id; required for action=set, verified against your memberships."`
	ListParams
}

type UsersInput struct {
	Action string `json:"action" jsonschema:"Currently only 'list' is supported."`
	Org    string `json:"org,omitempty" jsonschema:"Optional organization id; defaults to DATUM_ORG env or the active organization."`
	ListParams
}

func resolveProjectName(ctx context.Context, override string) (string, error) {
	if override != "" {
		return override, nil
	}
	if p, _ := activeProjectOrEmpty(ctx); p != "" {
		return p, nil
	}
	return "", fmt.Errorf("no active project set; pass 'project' in request, set DATUM_PROJECT env, or call projects action set")
}

func resolveOrgName(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	if v := activeOrgOrEmpty(); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("no active organization set; set DATUM_ORG env, pass 'org', or call organizations action set")
}

// orgNamespace is the namespace an organization's own resources live in, on
// that organization's control plane: its memberships and its billing.
func orgNamespace(org string) string {
	return "organization-" + org
}

// projectOrganization is api.ProjectOrganization, swappable in tests.
var projectOrganization = api.ProjectOrganization

// resolveScopeOrg returns the organization an organization-scoped tool reads.
// Named on the call it is 'org', else the organization that owns 'project'.
// Otherwise it comes from the session, which can hold two answers: the active
// organization (DATUM_ORG, then 'organizations' set) and the organization that
// owns the active project. With one of them set, that one is used, so a
// session that only ever set a project (DATUM_PROJECT and a service account's
// own project included) still works. With both set they have to agree: an
// organization saved in an earlier session and a project in another one would
// otherwise return the wrong organization's invoices with nothing to show for
// it, so that call fails, names both, and asks for 'org'.
func resolveScopeOrg(ctx context.Context, orgOverride, projectOverride string) (string, *SuggestedAction, error) {
	if o := strings.TrimSpace(orgOverride); o != "" {
		return o, nil, nil
	}
	if p := strings.TrimSpace(projectOverride); p != "" {
		o, err := projectOrganization(ctx, p)
		if err != nil {
			return "", nil, fmt.Errorf("couldn't find the organization that owns project %q (%w); pass 'org' to name it", p, err)
		}
		return o, nil, nil
	}

	activeOrg := activeOrgOrEmpty()
	p, projectSource := activeProjectOrEmpty(ctx)
	switch {
	case activeOrg == "" && p == "":
		return "", suggestListOrgs(), fmt.Errorf("no active organization or project set; pass 'org', set DATUM_ORG env, or call organizations action set")
	case p == "":
		return activeOrg, nil, nil
	}
	owner, err := projectOrganization(ctx, p)
	switch {
	case err != nil && activeOrg == "":
		return "", nil, fmt.Errorf("couldn't find the organization that owns project %q (%w); pass 'org' to name it", p, err)
	case err != nil:
		// Not the active organization instead: without the project's owner
		// there's no telling whether the two agree.
		return "", nil, fmt.Errorf("couldn't tell which organization to read: the active organization is %q (%s), but the "+
			"organization that owns the active project %q (%s) couldn't be read (%w), so they may not be the same; "+
			"pass 'org' to name the one you mean", activeOrg, activeOrgSource(), p, projectSource, err)
	case activeOrg == "" || strings.EqualFold(activeOrg, owner):
		return owner, nil, nil
	}
	return "", nil, fmt.Errorf("the active organization and the active project disagree, so nothing was read: the active "+
		"organization is %q (%s), but the active project %q (%s) belongs to organization %q. Ask which organization is "+
		"meant if it isn't clear, then repeat the call with org=%q or org=%q",
		activeOrg, activeOrgSource(), p, projectSource, owner, owner, activeOrg)
}

// activeOrgSource says where activeOrgOrEmpty's answer came from, in the
// words activeProjectOrEmpty uses for a project's.
func activeOrgSource() string {
	if os.Getenv("DATUM_ORG") != "" {
		return "DATUM_ORG"
	}
	return "organizations set"
}

// activeOrgOrEmpty mirrors resolveOrgName's precedence (DATUM_ORG env, then
// the persisted active org) but never errors, returning "" when unset. Used
// by the 'context' tool, which reports state rather than requiring it.
func activeOrgOrEmpty() string {
	if v := os.Getenv("DATUM_ORG"); v != "" {
		return v
	}
	o, _ := org.GetActive()
	return o
}

// fullActions is the complete action set a crudResource supports when
// Actions is left unset.
var fullActions = []Action{ActionList, ActionGet, ActionCreate, ActionUpdate, ActionDelete}

// crudResource describes a single CRD-backed resource exposed as an MCP tool.
// Every resource tool shares this implementation so that response cleaning,
// error handling, and descriptions only need to be correct once.
type crudResource struct {
	Tool      string
	Group     string
	Kind      string
	Namespace string // "" for cluster-scoped resources
	// OrgScoped marks a kind that belongs to an organization rather than a
	// project (billing): it's read from the organization's control plane, in
	// the organization's own namespace (see orgNamespace), so Namespace is
	// unused. A project's control plane serves these kinds too, but holds
	// none of them: reading one there returns an empty list, not an error.
	OrgScoped bool
	Note      string // optional extra sentence appended to the tool description
	// Actions restricts which actions this tool supports. Leaving it nil
	// means the full list|get|create|update|delete set; some resources are
	// system-managed and only support a subset (e.g. list|get|delete for a
	// kind a user can inspect and release but never directly create).
	Actions []Action
	// Toolset gates registration behind DATUM_MCP_ENABLE_TOOLSETS /
	// DATUM_MCP_DISABLE_TOOLSETS and the 'toolsets' tool. "" means core:
	// always registered.
	Toolset string
}

func (r crudResource) allowedActions() []Action {
	if len(r.Actions) == 0 {
		return fullActions
	}
	return r.Actions
}

func (r crudResource) allows(a Action) bool {
	for _, allowed := range r.allowedActions() {
		if allowed == a {
			return true
		}
	}
	return false
}

func (r crudResource) readOnly() bool {
	return !r.allows(ActionCreate) && !r.allows(ActionUpdate) && !r.allows(ActionDelete)
}

func (r crudResource) actions() string {
	allowed := r.allowedActions()
	parts := make([]string, len(allowed))
	for i, a := range allowed {
		parts[i] = string(a)
	}
	return strings.Join(parts, "|")
}

func (r crudResource) suggestValidAction() *SuggestedAction {
	return suggestActions(r.Tool, r.actions())
}

func (r crudResource) description() string {
	// Per-field detail (body's deep-merge semantics, dryRun, resourceVersion,
	// pagination, etc.) lives solely in the input schema's own field
	// descriptions now - restating it here would just be the same bytes
	// twice in every model-visible copy of this tool.
	d := fmt.Sprintf(
		"Manage %s resources (%s/%s). Requires an active project (set via 'projects', action=set) or pass 'project'. "+
			"Typical sequence: organizations set -> projects set -> %s list, then get/create/update/delete. Actions: %s.",
		r.Kind, r.Group, r.Kind, r.Tool, r.actions(),
	)
	if r.OrgScoped {
		verb := "Manage"
		if r.readOnly() {
			verb = "Read"
		}
		d = fmt.Sprintf(
			"%s %s resources (%s/%s), which belong to an organization, not a project. Reads the organization named by 'org', "+
				"else the one that owns 'project', else the active organization or the one that owns the active project: "+
				"if both are set and differ, the call fails naming both; repeat it with 'org'. Actions: %s.",
			verb, r.Kind, r.Group, r.Kind, r.actions(),
		)
	}
	if r.Note != "" {
		d += " " + r.Note
	}
	if o := omissionFor(r.Group, r.Kind); o != nil {
		d += " " + o.Note
	}
	return d
}

// inputSchema is RoutedInput's schema without the fields none of this tool's
// actions read, e.g. body/dryRun/resourceVersion on a list|get-only tool:
// every tools/list repeats this schema once per tool, so a field that can
// only be rejected costs context in every session for nothing.
func (r crudResource) inputSchema() (*jsonschema.Schema, error) {
	s, err := jsonschema.For[RoutedInput](nil)
	if err != nil {
		return nil, err
	}
	writes := r.allows(ActionCreate) || r.allows(ActionUpdate)
	unused := map[string]bool{
		"body":            !writes,
		"dryRun":          !writes && !r.allows(ActionDelete),
		"resourceVersion": !r.allows(ActionUpdate) && !r.allows(ActionDelete),
		"org":             !r.OrgScoped,
	}
	for field, drop := range unused {
		if drop {
			delete(s.Properties, field)
		}
	}
	if r.OrgScoped {
		// The shared wording says a project overrides the active project,
		// which isn't what it does here.
		if p := s.Properties["project"]; p != nil {
			p.Description = "Optional project id; the organization that owns it is read. Ignored when 'org' is passed."
		}
		if o := s.Properties["org"]; o != nil {
			o.Description = "Optional organization id; overrides the active organization."
		}
	}
	return s, nil
}

func (r crudResource) annotations() *mcp.ToolAnnotations {
	ro := r.readOnly()
	destructive := !ro
	return &mcp.ToolAnnotations{
		ReadOnlyHint:    ro,
		DestructiveHint: &destructive,
		IdempotentHint:  false,
	}
}

// register adds the resource's tool to s.
func (r crudResource) register(s *mcp.Server) {
	schema, err := r.inputSchema()
	if err != nil {
		// RoutedInput is a fixed struct: this only fails if it stops
		// being one jsonschema can describe, which every test would catch.
		panic(fmt.Sprintf("%s input schema: %v", r.Tool, err))
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        r.Tool,
		Description: r.description(),
		InputSchema: schema,
		Annotations: r.annotations(),
	}, r.handler)
}

func (r crudResource) handler(ctx context.Context, _ *mcp.CallToolRequest, in RoutedInput) (*mcp.CallToolResult, any, error) {
	action := Action(strings.ToLower(strings.TrimSpace(string(in.Action))))
	// A single check covers both "this resource doesn't support that action"
	// and "that's not a recognized action at all": allowedActions() only
	// ever contains the five known Action values, so an unrecognized string
	// like "bogus" fails the same way a disallowed-but-valid action does.
	// It runs before auth so a bad action never starts a browser login.
	if !r.allows(action) {
		return errResult(fmt.Errorf("unsupported %s action: %s", r.Tool, in.Action), r.suggestValidAction())
	}
	if _, err := auth.EnsureAuth(ctx); err != nil {
		return errResult(err, nil)
	}
	target, suggestion, err := r.target(ctx, in)
	if err != nil {
		return errResult(err, suggestion)
	}
	cli, err := target.client(ctx)
	if err != nil {
		return errResult(err, nil)
	}
	// Everything below addresses the namespace the target resolved, which for
	// an organization-scoped kind isn't r.Namespace.
	r.Namespace = target.Namespace
	writeOpts := api.WriteOptions{DryRun: in.DryRun, ExpectedResourceVersion: in.ResourceVersion}
	switch action {
	case ActionList:
		list, err := api.FetchList(ctx, cli, r.Group, r.Kind, r.Namespace, in.ListParams.toAPIOptions())
		if err != nil {
			return errResult(err, nil)
		}
		return okResult(r.listEnvelope(list))
	case ActionGet:
		if in.ID == "" {
			return errResult(fmt.Errorf("invalid params: id is required"), nil)
		}
		obj, err := api.FetchObject(ctx, cli, r.Group, r.Kind, r.Namespace, in.ID)
		if err != nil {
			return errResult(err, nil)
		}
		return okResult(r.clean(obj))
	case ActionCreate:
		obj, err := api.CreateObject(ctx, cli, r.Group, r.Kind, r.Namespace, in.Body, writeOpts)
		if err != nil {
			return errResult(err, nil)
		}
		return okResult(withDryRunNote(r.clean(obj), in.DryRun))
	case ActionUpdate:
		if in.ID == "" {
			return errResult(fmt.Errorf("invalid params: id is required"), nil)
		}
		obj, err := api.UpdateObjectSpec(ctx, cli, r.Group, r.Kind, r.Namespace, in.ID, in.Body, writeOpts)
		if err != nil {
			var conflict *api.ConflictError
			if errors.As(err, &conflict) {
				return errResult(err, suggestGet(r.Tool, in.ID))
			}
			return errResult(err, nil)
		}
		return okResult(withDryRunNote(r.clean(obj), in.DryRun))
	case ActionDelete:
		if in.ID == "" {
			return errResult(fmt.Errorf("invalid params: id is required"), nil)
		}
		if err := api.DeleteObject(ctx, cli, r.Group, r.Kind, r.Namespace, in.ID, writeOpts); err != nil {
			var conflict *api.ConflictError
			if errors.As(err, &conflict) {
				return errResult(err, suggestGet(r.Tool, in.ID))
			}
			return errResult(err, nil)
		}
		return okResult(withDryRunNote(map[string]any{"deleted": in.ID}, in.DryRun))
	default:
		// Unreachable: the allows() check above already rejected anything
		// that isn't one of these five. Kept as a defensive fallback.
		return errResult(fmt.Errorf("unsupported %s action: %s", r.Tool, in.Action), r.suggestValidAction())
	}
}

// callTarget is where one call is sent: a project's control plane, or an
// organization's for an organization-scoped kind, and the namespace in it.
type callTarget struct {
	Org       string
	Project   string
	Namespace string
}

// The control plane clients a callTarget builds, swappable in tests.
var (
	newOrgClient     = api.NewOrgControlPlaneClient
	newProjectClient = api.NewProjectControlPlaneClient
)

func (t callTarget) client(ctx context.Context) (ctrlclient.Client, error) {
	if t.Org != "" {
		return newOrgClient(ctx, t.Org)
	}
	return newProjectClient(ctx, t.Project)
}

// target resolves where r's calls go for this input, with the recovery step
// to suggest when it can't.
func (r crudResource) target(ctx context.Context, in RoutedInput) (callTarget, *SuggestedAction, error) {
	if r.OrgScoped {
		o, suggestion, err := resolveScopeOrg(ctx, in.Org, in.Project)
		if err != nil {
			return callTarget{}, suggestion, err
		}
		return callTarget{Org: o, Namespace: orgNamespace(o)}, nil, nil
	}
	// Only reachable through 'resource': a project-scoped tool's own schema
	// has no 'org'. Refused rather than ignored, so a caller who meant an
	// organization isn't answered from a project.
	if strings.TrimSpace(in.Org) != "" {
		return callTarget{}, nil, fmt.Errorf("invalid params: 'org' only applies to organization-scoped kinds; %s is read from a project", r.Kind)
	}
	p, err := resolveProjectName(ctx, in.Project)
	if err != nil {
		return callTarget{}, suggestListProjects(), err
	}
	return callTarget{Project: p, Namespace: r.Namespace}, nil, nil
}

// withDryRunNote tags a successful write response as hypothetical when the
// caller asked for DryRun, so the agent doesn't mistake it for a persisted
// change.
func withDryRunNote(result map[string]any, dryRun bool) map[string]any {
	if dryRun {
		result["dryRun"] = true
	}
	return result
}

// crudResources is the declarative list of every CRD-backed resource tool.
// Adding a new resource here is a one-line change; see Phase 2 of the MCP
// enhancement plan for the generic/dynamic escape hatch this list is a
// stopgap for.
var crudResources = []crudResource{
	// Domain is core: a verified Domain is what both an ALB hostname and a
	// managed DNS zone build on, so it can't belong to either toolset.
	{Tool: "domains", Group: "networking.datumapis.com", Kind: "Domain", Namespace: "default"},

	// Every other tool shares a Toolset with its service's agent tools (see
	// agentToolsets), so one name sheds a service's whole surface, write
	// tools included, and nothing is left pointing at a guide or diagnose tool
	// that isn't registered.
	{Tool: "networkservices", Group: "networking.datumapis.com", Kind: "NetworkService", Namespace: "default", Toolset: "network",
		Note: "An HTTPProxy backend (spec.rules[].backends[].networkService) names one of these, not a Workload directly - and a Workload never auto-creates one. " +
			"spec.networkInterfaces.selector.matchLabels typically targets `compute.datumapis.com/workload-name: <workload-name>` to pick up that Workload's instances; spec.ports are the named ports to expose. " +
			"To find out why one sends traffic nowhere, use network_service_diagnose (network toolset) rather than its raw status."},
	{Tool: "httpproxies", Group: "networking.datumapis.com", Kind: "HTTPProxy", Namespace: "default", Toolset: "alb",
		Note: "An HTTPProxy is an Application Load Balancer. To read one, use alb_get/alb_diagnose (alb toolset) rather than its raw status: " +
			"its top-level conditions aggregate over hostnames and name none, and some read the opposite of how they look. " +
			"Call alb_guide before creating or changing one. " +
			"To change an existing one, use the alb_ change tools (alb_update, alb_header, alb_hostname, alb_route, alb_origin) rather than updating spec.rules here: " +
			"an update replaces the whole rules list, so rules you don't resend - Force HTTPS is its own rule - are deleted. " +
			"To attach a custom hostname, add it to spec.hostnames (see 'get' response's status.hostnameStatuses[].dnsRecords) rather than creating a DNSRecordSet by hand - " +
			"the Gateway controller auto-manages the correct DNS record for each entry in spec.hostnames, and a manually-created record for the same name will conflict with it and block certificate issuance."},
	{Tool: "httproutes", Group: "gateway.networking.k8s.io", Kind: "HTTPRoute", Namespace: "default", Toolset: "alb",
		Note: "Targets Gateway API HTTPRoute resources."},
	{Tool: "gateways", Group: "gateway.networking.k8s.io", Kind: "Gateway", Namespace: "default", Toolset: "alb",
		Note: "Targets Gateway API Gateway resources."},
	{Tool: "trafficprotectionpolicies", Group: "networking.datumapis.com", Kind: "TrafficProtectionPolicy", Namespace: "default", Toolset: "alb",
		Note: "Policies target either a Gateway or HTTPRoute via spec.targetRefs."},
	{Tool: "dnszones", Group: "dns.networking.miloapis.com", Kind: "DNSZone", Namespace: "default", Toolset: "dns",
		Note: "To find out why a zone isn't resolving, use dns_zone_diagnose (dns toolset) rather than its raw status. Call dns_guide before creating or changing one."},
	{Tool: "dnsrecordsets", Group: "dns.networking.miloapis.com", Kind: "DNSRecordSet", Namespace: "default", Toolset: "dns",
		Note: "One record set can hold several owner names, each with its own status: use dns_record_diagnose (dns toolset) rather than its raw status. Call dns_guide with skill='record-create' before adding or changing records."},
	{Tool: "dnszoneclasses", Group: "dns.networking.miloapis.com", Kind: "DNSZoneClass", Actions: []Action{ActionList, ActionGet}, Toolset: "dns",
		Note: "Cluster-scoped; lists the DNSZoneClasses available when creating a DNSZone."},

	// IPAM (toolset "ipam"). Mirrors datumctl's own class/pool/claim/allocation
	// grouping: classes are operator-authored and read-only; pools and claims
	// are the two things a user actually creates; allocations are system-
	// created records a user can only inspect and release.
	{Tool: "ipclasses", Group: "ipam.miloapis.com", Kind: "IPClass", Actions: []Action{ActionList, ActionGet}, Toolset: "ipam",
		Note: "Cluster-scoped and operator-authored (read-only): the kinds of address space a claim can name. Check a class's pools in its status before claiming from it - a class with no pool can't satisfy any claim."},
	{Tool: "ippools", Group: "ipam.miloapis.com", Kind: "IPPool", Toolset: "ipam",
		Note: "Cluster-scoped. Root pools declare a CIDR; child pools carve a sub-prefix from a parent. 'delete' releases a pool."},
	{Tool: "ipclaims", Group: "ipam.miloapis.com", Kind: "IPClaim", Namespace: "default", Toolset: "ipam",
		Note: "A claim names a class (see ipclasses) and a scope - never a pool, CIDR, or location; the server resolves those and reports the result in status.poolRef/status.allocatedCIDR. 'delete' releases the claim."},
	{Tool: "ipallocations", Group: "ipam.miloapis.com", Kind: "IPAllocation", Namespace: "default", Actions: []Action{ActionList, ActionGet, ActionDelete}, Toolset: "ipam",
		Note: "Created by the system when a claim is satisfied, never directly - there is no create/update action. 'delete' releases a held allocation back to its pool, e.g. one left behind by a claim released under reclaim policy Retain."},

	// Compute (toolset "compute"). Workload is the deeply-nested spec a user
	// writes (placements/template/runtime/sandbox/containers). Instances are
	// read through compute_instances_list (or 'resource' for one by name), so
	// they don't get a dedicated tool of their own.
	{Tool: "workloads", Group: "compute.datumapis.com", Kind: "Workload", Namespace: "default", Toolset: "compute",
		Note: "The spec is deeply nested (placements, template, runtime, sandbox, containers). Before constructing a body, call compute_guide with skill='workload-create' and build it with compute_workload_render, or inspect the shape with the 'apis' tool (group=compute.datumapis.com, version=v1alpha, kind=Workload, detail=structure). " +
			"To find out why one isn't available, use compute_workload_diagnose (compute toolset) rather than its raw status."},

	// Galactic VPC (toolset "vpc"). The long tail (subnetclaims, connector
	// advertisements/classes, network policies/interfaces/contexts/bindings,
	// etc.) is reachable via the generic 'resource' tool.
	{Tool: "networks", Group: "networking.datumapis.com", Kind: "Network", Namespace: "default", Toolset: "vpc"},
	{Tool: "subnets", Group: "networking.datumapis.com", Kind: "Subnet", Namespace: "default", Toolset: "vpc"},
	{Tool: "connectors", Group: "networking.datumapis.com", Kind: "Connector", Namespace: "default", Toolset: "vpc"},

	// Search (toolset "search"). Same create-a-query-get-synchronous-results
	// pattern as the 'activity' tool, but a single Kind, so it's a plain
	// crudResource rather than needing a queryType multiplexer.
	{Tool: "search", Group: "search.miloapis.com", Kind: "ResourceSearchQuery", Toolset: "search",
		Note: "The primary action is 'create': body.spec.query (required), body.spec.limit, body.spec.targetResources " +
			"(optional [{group,kind,version}] to scope to specific kinds) - results come back in the same response's status.results, nothing is persisted the way domains/dnszones/etc. are."},

	// IAM (toolset "iam"), read-only. Write access (granting roles/
	// permissions) is deferred to a later phase pending a safety design -
	// see #81. These two cover the most common agent need: auditing who has
	// access, not managing it.
	{Tool: "roles", Group: "iam.miloapis.com", Kind: "Role", Namespace: "default", Actions: []Action{ActionList, ActionGet}, Toolset: "iam",
		Note: "Datum IAM roles (iam.miloapis.com), not plain Kubernetes RBAC Roles - the control plane exposes both under the same Kind name."},
	{Tool: "policybindings", Group: "iam.miloapis.com", Kind: "PolicyBinding", Namespace: "default", Actions: []Action{ActionList, ActionGet}, Toolset: "iam",
		Note: "Binds a Role (see roles) to subjects (User/Group/ServiceAccount) over a resourceSelector."},

	// Services (toolset "services"): the platform's service catalog, and a
	// project's own requests to use one. ServiceConsumer (the provider-side,
	// approval-only object) is deliberately not exposed - its schema says
	// "Providers never create these directly."
	{Tool: "services", Group: "services.miloapis.com", Kind: "Service", Actions: []Action{ActionList, ActionGet}, Toolset: "services",
		Note: "Cluster-scoped: the platform's service catalog. Read-only."},
	{Tool: "serviceentitlements", Group: "services.miloapis.com", Kind: "ServiceEntitlement", Actions: []Action{ActionList, ActionGet, ActionCreate}, Toolset: "services",
		Note: "Cluster-scoped. 'create' is how a project requests access to a service (what `datumctl services enable` does): " +
			"body.spec.serviceRef.name (required, a name from 'services'), body.spec.requestMessage (optional, for services that require provider approval). " +
			"No 'update'/'delete': removing a project's access to a service isn't something to expose generically here."},

	// Billing (toolset "billing"), read-only: reporting, not configuration.
	// Billing belongs to an organization: these kinds live in its control
	// plane, in namespace organization-<org>, never in a project's "default"
	// (where every one of these lists comes back empty). They are kinds
	// billing's own viewer role (billing.miloapis.com-viewer) grants together.
	//
	// A BillingAccount comes back without its contact details and tax IDs,
	// through this tool and every other (see omittedByKind).
	//
	// PaymentMethod is in that role too and has no tool here on purpose: the
	// stored resource carries the card's billing address and its AVS/CVC check
	// results, which billing's own assistant tools summarise away (brand,
	// last4, expiry). It should arrive as that summary, not as the stored
	// object, and 'resource' can't read it either: it only reads an
	// organization for a kind that has an organization-scoped tool here.
	{Tool: "billingaccounts", Group: "billing.miloapis.com", Kind: "BillingAccount", OrgScoped: true, Actions: []Action{ActionList, ActionGet}, Toolset: "billing",
		Note: "status.phase is Provisioning, Ready, Suspended or Archived, and status.conditions say what is wrong. Which projects bill to an account is in billingaccountbindings."},
	{Tool: "invoices", Group: "billing.miloapis.com", Kind: "Invoice", OrgScoped: true, Actions: []Action{ActionList, ActionGet}, Toolset: "billing",
		Note: "spec.billingAccountRef.name is the account and spec.period what it covers; status has number, phase (Open, Paid, PastDue or Void), " +
			"total, amountDue, dueDate and documentUri, the hosted page to view, download or pay it."},
	{Tool: "billingaccountbindings", Group: "billing.miloapis.com", Kind: "BillingAccountBinding", OrgScoped: true, Actions: []Action{ActionList, ActionGet}, Toolset: "billing",
		Note: "One binding says spec.projectRef.name bills to spec.billingAccountRef.name. Re-binding a project creates a new binding, so use the one " +
			"whose status.phase is Active; Superseded ones are history."},
	{Tool: "creditgrants", Group: "billing.miloapis.com", Kind: "CreditGrant", OrgScoped: true, Actions: []Action{ActionList, ActionGet}, Toolset: "billing",
		Note: "Credit given to a billing account (spec.amount, spec.reason, status.phase, status.expiresAt), drawn down by usage before anything is charged. " +
			"The balance left isn't on the resource."},
}

// toolsetSelection is which optional toolsets this server has.
// DATUM_MCP_ENABLE_TOOLSETS is what's loaded at startup (unset means
// defaultToolsets, "all" means every one); anything else can be loaded
// mid-session with the 'toolsets' tool. DATUM_MCP_DISABLE_TOOLSETS is taken
// away from both: a disabled toolset is neither loaded nor loadable. Core
// (Toolset "") is always registered and isn't named in either list.
type toolsetSelection struct {
	enable  map[string]bool
	disable map[string]bool
}

// defaultToolsets is what's loaded at startup when DATUM_MCP_ENABLE_TOOLSETS
// is unset. Every other toolset is one 'toolsets' action=load away, so this is
// kept small: the full set is 83 tools, and a client pays for every listed
// tool in context each session whether it's called or not.
var defaultToolsets = []string{"alb", "dns", "network"}

func selectedToolsets() toolsetSelection {
	enable := parseToolsets(os.Getenv("DATUM_MCP_ENABLE_TOOLSETS"))
	if enable == nil {
		enable = map[string]bool{}
		for _, t := range defaultToolsets {
			enable[t] = true
		}
	}
	return toolsetSelection{
		enable:  enable,
		disable: parseToolsets(os.Getenv("DATUM_MCP_DISABLE_TOOLSETS")),
	}
}

// parseToolsets reads a comma-separated toolset list, case-insensitively.
// It returns nil only for an empty value, so DATUM_MCP_ENABLE_TOOLSETS=core
// still means "core only" rather than the default. "core" itself is dropped:
// it's never optional. "all" stands for every toolset.
func parseToolsets(v string) map[string]bool {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	set := map[string]bool{}
	for _, t := range strings.Split(v, ",") {
		t = strings.ToLower(strings.TrimSpace(t))
		switch t {
		case "", "core":
		case "all":
			for _, k := range knownToolsets() {
				set[k] = true
			}
		default:
			set[t] = true
		}
	}
	return set
}

// on reports whether a toolset is loaded at startup.
func (s toolsetSelection) on(toolset string) bool {
	if toolset == "" {
		return true
	}
	return s.enable[toolset] && !s.disable[toolset]
}

// loadable reports whether a toolset can be loaded at all, now or later.
func (s toolsetSelection) loadable(toolset string) bool {
	return toolset == "" || !s.disable[toolset]
}

// unknown returns the names in either list that aren't a toolset, so a typo
// doesn't silently leave everything (or nothing) registered.
func (s toolsetSelection) unknown() []string {
	known := map[string]bool{}
	for _, t := range knownToolsets() {
		known[t] = true
	}
	var out []string
	for _, set := range []map[string]bool{s.enable, s.disable} {
		for t := range set {
			if !known[t] {
				out = append(out, t)
			}
		}
	}
	sort.Strings(out)
	return out
}

// knownToolsets is every optional toolset name, sorted.
func knownToolsets() []string {
	set := map[string]bool{"resource": true, "activity": true}
	for _, r := range crudResources {
		if r.Toolset != "" {
			set[r.Toolset] = true
		}
	}
	for _, t := range agentToolsets {
		set[t.Name] = true
	}
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// Organization memberships tool: list|get|set
func toolOrganizationMemberships(ctx context.Context, _ *mcp.CallToolRequest, in OrgMembershipsInput) (*mcp.CallToolResult, any, error) {
	a := strings.ToLower(strings.TrimSpace(in.Action))
	if a == "" {
		a = "list"
	}
	if _, err := auth.EnsureAuth(ctx); err != nil {
		return errResult(err, nil)
	}
	if a == "get" {
		return okResult(map[string]string{"organization": activeOrgOrEmpty()})
	}
	userID, err := currentUserID(ctx)
	if err != nil {
		return discoveryErr(ctx, err)
	}
	ucli, err := api.NewUserControlPlaneClient(ctx, userID)
	if err != nil {
		return errResult(err, nil)
	}
	switch a {
	case "list":
		list, err := api.FetchList(ctx, ucli, "resourcemanager.miloapis.com", "OrganizationMembership", "", in.ListParams.toAPIOptions())
		if err != nil {
			return discoveryErr(ctx, err)
		}
		return okResult(listEnvelope(list))
	case "set":
		name := strings.TrimSpace(in.Name)
		if name == "" {
			return errResult(fmt.Errorf("invalid params: name is required"), nil)
		}
		// Membership verification always checks the full set, independent of
		// any list-only pagination the caller passed in, and must not miss a
		// membership just because the caller has more than one page of them.
		memItems, err := api.FetchAllItems(ctx, ucli, "resourcemanager.miloapis.com", "OrganizationMembership", "")
		if err != nil {
			return discoveryErr(ctx, err)
		}
		allowed := false
		for _, it := range memItems {
			orgName, _, _ := unstructured.NestedString(it.Object, "spec", "organizationRef", "name")
			if strings.EqualFold(orgName, name) {
				allowed = true
				break
			}
		}
		if !allowed {
			return errResult(fmt.Errorf("you are not a member of organization %q", name), suggestListOrgs())
		}
		if err := org.SetActive(name); err != nil {
			return errResult(err, nil)
		}
		return okResult(map[string]string{"organization": name})
	default:
		return errResult(fmt.Errorf("unsupported organizations action: %s", in.Action), suggestActions("organizations", "list|get|set"))
	}
}

// Projects tool: list/set/get/create (list/create require an organization)
func toolProjects(ctx context.Context, _ *mcp.CallToolRequest, in ProjectsInput) (*mcp.CallToolResult, any, error) {
	a := strings.ToLower(strings.TrimSpace(in.Action))
	if _, err := auth.EnsureAuth(ctx); err != nil {
		return errResult(err, nil)
	}
	switch a {
	case "get":
		p, source := activeProjectOrEmpty(ctx)
		return okResult(map[string]string{"project": p, "source": source})
	case "set":
		name, _ := in.Body["name"].(string)
		if name == "" {
			return errResult(fmt.Errorf("invalid params: body.name is required"), nil)
		}
		if suggestion, err := verifyProject(ctx, in.Org, name); err != nil {
			return errResult(err, suggestion)
		}
		if err := project.SetActive(name); err != nil {
			return errResult(fmt.Errorf("couldn't save %q as the active project (%w); set DATUM_PROJECT=%s instead", name, err, name), nil)
		}
		return okResult(map[string]string{"project": name})
	}
	orgName, err := resolveOrgName(in.Org)
	if err != nil {
		if serviceAccountProject(ctx) != "" {
			return discoveryErr(ctx, err)
		}
		return errResult(err, suggestListOrgs())
	}
	cli, err := api.NewOrgControlPlaneClient(ctx, orgName)
	if err != nil {
		return errResult(err, nil)
	}
	switch a {
	case "list":
		list, err := api.FetchList(ctx, cli, "resourcemanager.miloapis.com", "Project", "", in.ListParams.toAPIOptions())
		if err != nil {
			return discoveryErr(ctx, err)
		}
		return okResult(listEnvelope(list))
	case "create":
		if in.Body == nil {
			return errResult(fmt.Errorf("invalid params: body is required for create"), nil)
		}
		obj, err := api.CreateObject(ctx, cli, "resourcemanager.miloapis.com", "Project", "", in.Body, api.WriteOptions{DryRun: in.DryRun})
		if err != nil {
			return errResult(err, nil)
		}
		return okResult(withDryRunNote(api.CleanObject(obj), in.DryRun))
	default:
		return errResult(fmt.Errorf("unsupported projects action: %s", in.Action), suggestActions("projects", "list|get|set|create"))
	}
}

// Users tool: list users in an organization (requires active org or 'org')
func toolUsers(ctx context.Context, _ *mcp.CallToolRequest, in UsersInput) (*mcp.CallToolResult, any, error) {
	a := strings.ToLower(strings.TrimSpace(in.Action))
	if a == "" {
		a = "list"
	}
	if _, err := auth.EnsureAuth(ctx); err != nil {
		return errResult(err, nil)
	}
	orgName, err := resolveOrgName(in.Org)
	if err != nil {
		return errResult(err, suggestListOrgs())
	}
	cli, err := api.NewOrgControlPlaneClient(ctx, orgName)
	if err != nil {
		return errResult(err, nil)
	}
	switch a {
	case "list":
		list, err := api.FetchList(ctx, cli, "resourcemanager.miloapis.com", "OrganizationMembership", orgNamespace(orgName), in.ListParams.toAPIOptions())
		if err != nil {
			return errResult(err, nil)
		}
		return okResult(listEnvelope(list))
	default:
		return errResult(fmt.Errorf("unsupported users action: %s", in.Action), suggestActions("users", "list"))
	}
}

// APIs tool: list/get CRDs under the project control-plane.
func toolAPIs(ctx context.Context, _ *mcp.CallToolRequest, in APIInfoInput) (*mcp.CallToolResult, any, error) {
	if _, err := auth.EnsureAuth(ctx); err != nil {
		return errResult(err, nil)
	}
	p, err := resolveProjectName(ctx, in.Project)
	if err != nil {
		return errResult(err, suggestListProjects())
	}
	a := strings.ToLower(strings.TrimSpace(in.Action))
	if a == "" {
		a = "get"
	}
	switch a {
	case "list":
		var out any
		if err := api.ListResourceDefinitions(ctx, p, &out); err != nil {
			return errResult(err, nil)
		}
		return okResult(out)
	case "get":
		g := strings.TrimSpace(in.Group)
		v := strings.TrimSpace(in.Version)
		if g == "" || v == "" {
			return errResult(fmt.Errorf("invalid params: group and version are required for get"), nil)
		}
		structureOnly := strings.EqualFold(strings.TrimSpace(in.Detail), "structure")
		var out any
		if err := api.GetResourceDefinition(ctx, p, g, v, strings.TrimSpace(in.Kind), structureOnly, &out); err != nil {
			return errResult(err, nil)
		}
		return okResult(out)
	default:
		return errResult(fmt.Errorf("unsupported apis action: %s", in.Action), suggestActions("apis", "list|get"))
	}
}

// Version is the server's release version, reported to clients during the
// MCP initialize handshake. It is stamped at build time into
// internal/version, which is where -ldflags "-X ..." has to point.
var Version = version.Version

// NewMCPServer constructs the MCP server with all registered tools.
func NewMCPServer() *mcp.Server {
	toolsets := selectedToolsets()
	s := mcp.NewServer(&mcp.Implementation{Name: "datum-mcp", Version: Version},
		&mcp.ServerOptions{Instructions: serverInstructions(toolsets)})

	notDestructive := false
	mcp.AddTool(s, &mcp.Tool{
		Name: "organizations",
		Description: "Discover and switch the active Datum Cloud organization. Most other tools require an active organization " +
			"(directly, via 'org', or via DATUM_ORG env). Actions: list (your organization memberships, paginated: default 100/page, " +
			"max 500; limit/continue/labelSelector/fieldSelector) | get (currently active org) | set (name: '<org-id>', verified against " +
			"your memberships). Typical sequence: list -> pick an org -> set. " +
			"If a tool fails with \"no active organization set\", call this tool with action=list, choose one, then action=set. " +
			"Service accounts can't list organizations and don't need one: their own project is used by default.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &notDestructive, IdempotentHint: true},
	}, toolOrganizationMemberships)

	mcp.AddTool(s, &mcp.Tool{
		Name: "projects",
		Description: "Discover, switch, and create Datum Cloud projects within an organization. Most resource tools (domains, dnszones, etc.) " +
			"require an active project: DATUM_PROJECT env, else the one set here, else a service account's own project. Actions: list (org " +
			"required, via 'org' field or active org; paginated: default 100/page, max 500; limit/continue/labelSelector/fieldSelector) | " +
			"get (active project and its source) | set (body.name: '<project-id>', verified to exist; no org needed if you know the id) | create (body: Project manifest; dryRun to validate without persisting). " +
			"Typical sequence: organizations set -> projects list -> projects set. " +
			"If a tool fails with \"no active project set\", call this tool with action=list then action=set.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &notDestructive, IdempotentHint: false},
	}, toolProjects)

	mcp.AddTool(s, &mcp.Tool{
		Name: "users",
		Description: "List organization memberships (users) for an organization. Requires an active organization, or pass 'org'. " +
			"Actions: list (paginated: default 100/page, max 500; limit/continue/labelSelector/fieldSelector).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, toolUsers)

	mcp.AddTool(s, &mcp.Tool{
		Name: "apis",
		Description: "Discover CRD groups/versions/resources, or fetch the OpenAPI schema for a specific Kind, under the current project " +
			"control-plane. Useful to inspect the fields of resource kinds that don't have a dedicated tool. Actions: list (group/version/resource " +
			"names) | get (requires group, version, kind; optional detail='structure' for a condensed shape instead of the full schema). " +
			"Fields: project (optional).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, toolAPIs)

	if unknown := toolsets.unknown(); len(unknown) > 0 {
		log.Printf("ignoring unknown toolsets %s; known toolsets: %s", strings.Join(unknown, ", "), strings.Join(knownToolsets(), ", "))
	}
	for _, r := range crudResources {
		if r.Toolset == "" {
			r.register(s)
		}
	}

	contextDestructive := false
	mcp.AddTool(s, &mcp.Tool{
		Name:        "context",
		Description: contextToolDescription,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &contextDestructive, IdempotentHint: true},
	}, toolContext)

	loader := newToolsetLoader(s, toolsets)
	for _, name := range knownToolsets() {
		if toolsets.on(name) {
			loader.load(name)
		}
	}
	loader.registerTool()
	registerPrompts(s, loader.isLoaded)
	s.AddReceivingMiddleware(loader.unknownToolMiddleware, clientInfoMiddleware)

	return s
}

// clientInfoMiddleware puts the calling MCP client's name and version into the
// context, so the requests a call makes to Datum Cloud can name it in their
// User-Agent. It travels in the context rather than a global because in http
// mode one server answers many sessions at once.
func clientInfoMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if ss, ok := req.GetSession().(*mcp.ServerSession); ok && ss != nil {
			if p := ss.InitializeParams(); p != nil && p.ClientInfo != nil {
				ctx = api.WithClientInfo(ctx, p.ClientInfo.Name, p.ClientInfo.Version)
			}
		}
		return next(ctx, method, req)
	}
}

// Run starts the server over stdio (default transport).
func Run(ctx context.Context) error {
	s := NewMCPServer()
	return s.Run(ctx, &mcp.StdioTransport{})
}

// isLoopbackHost reports whether host is a loopback address or "localhost".
// An empty host (http.Server's convention for "all interfaces") and the
// explicit all-interfaces forms ("0.0.0.0", "::") are deliberately not
// loopback.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// shutdownGracePeriod bounds how long RunHTTP waits for in-flight requests to
// finish on a graceful shutdown before force-closing remaining connections.
const shutdownGracePeriod = 10 * time.Second

// RunHTTP starts the server using the streamable HTTP transport on host:port.
// This is for a client that connects to an already-running server by URL
// (an HTTP-type MCP client config), not one that spawns datum-mcp itself as
// a subprocess - that's what stdio mode (the default) is for. Shuts down
// gracefully when ctx is canceled (e.g. on SIGINT/SIGTERM - see cmd/datum-mcp).
//
// This transport has no authentication or Origin check of its own: every
// tool call runs with whatever Datum Cloud credentials this process has
// (the operator's own, via EnsureAuth). Anyone who can reach host:port can
// act as that operator against Datum Cloud. Refuses to bind to a
// non-loopback host unless allowNonLoopback is set.
func RunHTTP(ctx context.Context, host string, port int, allowNonLoopback bool) error {
	if !allowNonLoopback && !isLoopbackHost(host) {
		return fmt.Errorf(
			"refusing to bind http mode to non-loopback host %q: this transport has no authentication or Origin check of its own - "+
				"anyone who can reach it can act as you against Datum Cloud. Use a loopback host (localhost/127.0.0.1), or pass "+
				"--allow-non-loopback if you understand the risk and have your own access control in front of it",
			host,
		)
	}
	addr := fmt.Sprintf("%s:%d", host, port)

	s := NewMCPServer()
	handler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server { return s }, nil)
	httpServer := &http.Server{
		Addr:    addr,
		Handler: handler,
		// Bounds how long reading request headers may take, so a client that
		// trickles headers in slowly (deliberately or not) can't tie up a
		// connection indefinitely (a "slowloris"-style stall).
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- httpServer.ListenAndServe()
	}()
	log.Printf("datum-mcp listening (http) on %s", addr)

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		return gracefulShutdown(httpServer, shutdownGracePeriod)
	}
}

// gracefulShutdown shuts srv down within gracePeriod; if that doesn't finish
// in time (or fails outright), it force-closes remaining connections instead
// of returning the timeout as an error; a requested shutdown that merely
// needed longer than the grace period is not a fatal condition, and
// previously propagated as one up to main's log.Fatal.
func gracefulShutdown(srv *http.Server, gracePeriod time.Duration) error {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), gracePeriod)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
	}
	return nil
}
