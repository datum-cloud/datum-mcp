package server

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/datum-cloud/datum-mcp/internal/keyring"
	"github.com/datum-cloud/datum-mcp/internal/org"
	"github.com/datum-cloud/datum-mcp/internal/project"
)

// noActiveState clears the stored active organization and project (the
// keyring mock is process-global) and the environment that overrides them,
// and clears whatever the test stores again when it ends, so the tests after
// it start from nothing as well.
func noActiveState(t *testing.T) {
	t.Helper()
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)
	for _, k := range []string{"DATUM_ORG", "DATUM_PROJECT", "DATUM_TOKEN"} {
		t.Setenv(k, "")
	}
}

// stubProjectOwners answers the project-to-organization lookup from owners,
// and returns the projects that were looked up.
func stubProjectOwners(t *testing.T, owners map[string]string) *[]string {
	t.Helper()
	var asked []string
	prev := projectOrganization
	projectOrganization = func(_ context.Context, name string) (string, error) {
		asked = append(asked, name)
		if o, ok := owners[name]; ok {
			return o, nil
		}
		return "", errors.New("projects \"" + name + "\" is forbidden")
	}
	t.Cleanup(func() { projectOrganization = prev })
	return &asked
}

// TestResolveScopeOrg covers 'org' > the owner of 'project' > the session's
// active organization and active project's owner, which have to agree.
func TestResolveScopeOrg(t *testing.T) {
	ctx := context.Background()
	owners := map[string]string{"proj-a": "org-a", "proj-b": "org-b", "sa-proj": "org-sa"}

	t.Run("'org' wins without a lookup", func(t *testing.T) {
		noActiveState(t)
		t.Setenv("DATUM_ORG", "env-org")
		asked := stubProjectOwners(t, owners)
		got, _, err := resolveScopeOrg(ctx, "explicit-org", "proj-a")
		if err != nil || got != "explicit-org" {
			t.Fatalf("expected the explicit org, got %q err=%v", got, err)
		}
		if len(*asked) != 0 {
			t.Errorf("expected no project lookup, got %v", *asked)
		}
	})

	t.Run("'project' resolves to its organization, over the active one", func(t *testing.T) {
		noActiveState(t)
		t.Setenv("DATUM_ORG", "env-org")
		stubProjectOwners(t, owners)
		got, _, err := resolveScopeOrg(ctx, "", "proj-b")
		if err != nil || got != "org-b" {
			t.Fatalf("expected proj-b's organization, got %q err=%v", got, err)
		}
	})

	t.Run("only an active organization is used as it is", func(t *testing.T) {
		noActiveState(t)
		if err := org.SetActive("stored-org"); err != nil {
			t.Fatal(err)
		}
		asked := stubProjectOwners(t, owners)
		got, _, err := resolveScopeOrg(ctx, "", "")
		if err != nil || got != "stored-org" {
			t.Fatalf("expected the stored active org, got %q err=%v", got, err)
		}
		t.Setenv("DATUM_ORG", "env-org")
		if got, _, _ := resolveScopeOrg(ctx, "", ""); got != "env-org" {
			t.Errorf("expected DATUM_ORG to win over the stored org, got %q", got)
		}
		if len(*asked) != 0 {
			t.Errorf("expected no project lookup with no active project, got %v", *asked)
		}
	})

	t.Run("an active organization and project that agree are used", func(t *testing.T) {
		noActiveState(t)
		// Saved by 'organizations' set in whatever case the caller typed.
		if err := org.SetActive("Org-A"); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DATUM_PROJECT", "proj-a")
		asked := stubProjectOwners(t, owners)
		got, _, err := resolveScopeOrg(ctx, "", "")
		if err != nil || got != "org-a" {
			t.Fatalf("expected org-a, as the API names it, got %q err=%v", got, err)
		}
		if !reflect.DeepEqual(*asked, []string{"proj-a"}) {
			t.Errorf("expected the active project's owner to be checked, got %v", *asked)
		}
	})

	t.Run("an active organization and project that disagree are refused", func(t *testing.T) {
		noActiveState(t)
		if err := org.SetActive("org-b"); err != nil {
			t.Fatal(err)
		}
		if err := project.SetActive("proj-a"); err != nil {
			t.Fatal(err)
		}
		stubProjectOwners(t, owners)
		got, _, err := resolveScopeOrg(ctx, "", "")
		if err == nil || got != "" {
			t.Fatalf("expected no organization to be chosen, got %q err=%v", got, err)
		}
		for _, want := range []string{
			`active organization is "org-b" (organizations set)`,
			`active project "proj-a" (projects set) belongs to organization "org-a"`,
			`org="org-a"`, `org="org-b"`, "nothing was read",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("expected the error to say %q, got: %v", want, err)
			}
		}
		// Naming either on the call settles it.
		if got, _, err := resolveScopeOrg(ctx, "org-b", ""); err != nil || got != "org-b" {
			t.Errorf("expected an explicit org to win without a conflict, got %q err=%v", got, err)
		}
		if got, _, err := resolveScopeOrg(ctx, "", "proj-a"); err != nil || got != "org-a" {
			t.Errorf("expected an explicit project to win without a conflict, got %q err=%v", got, err)
		}
		// The environment is named as the source when that's where it came from.
		t.Setenv("DATUM_ORG", "env-org")
		t.Setenv("DATUM_PROJECT", "proj-b")
		_, _, err = resolveScopeOrg(ctx, "", "")
		if err == nil || !strings.Contains(err.Error(), `"env-org" (DATUM_ORG)`) || !strings.Contains(err.Error(), `"proj-b" (DATUM_PROJECT)`) {
			t.Errorf("expected the conflict to name DATUM_ORG and DATUM_PROJECT, got: %v", err)
		}
	})

	t.Run("an active project whose owner can't be read doesn't fall back to the active organization", func(t *testing.T) {
		noActiveState(t)
		if err := org.SetActive("org-b"); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DATUM_PROJECT", "unreadable")
		stubProjectOwners(t, owners)
		got, _, err := resolveScopeOrg(ctx, "", "")
		if err == nil || got != "" {
			t.Fatalf("expected no organization to be chosen, got %q err=%v", got, err)
		}
		for _, want := range []string{"couldn't tell which organization to read", `"org-b"`, `"unreadable"`, "pass 'org'"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("expected the error to say %q, got: %v", want, err)
			}
		}
		if got, _, err := resolveScopeOrg(ctx, "org-b", ""); err != nil || got != "org-b" {
			t.Errorf("expected an explicit org to still work, got %q err=%v", got, err)
		}
	})

	t.Run("with only an active project, its organization is used", func(t *testing.T) {
		noActiveState(t)
		t.Setenv("DATUM_PROJECT", "proj-a")
		asked := stubProjectOwners(t, owners)
		got, _, err := resolveScopeOrg(ctx, "", "")
		if err != nil || got != "org-a" {
			t.Fatalf("expected proj-a's organization, got %q err=%v", got, err)
		}
		if !reflect.DeepEqual(*asked, []string{"proj-a"}) {
			t.Errorf("expected one lookup of proj-a, got %v", *asked)
		}
	})

	t.Run("a service account's own project resolves too", func(t *testing.T) {
		noActiveState(t)
		t.Setenv("DATUM_TOKEN", "sa-token")
		stubIdentity(t, "robot@sa-proj.identity.miloapis.com")
		stubProjectOwners(t, owners)
		got, _, err := resolveScopeOrg(ctx, "", "")
		if err != nil || got != "org-sa" {
			t.Fatalf("expected the service account project's organization, got %q err=%v", got, err)
		}
	})

	t.Run("nothing set points at listing organizations", func(t *testing.T) {
		noActiveState(t)
		asked := stubProjectOwners(t, owners)
		_, suggestion, err := resolveScopeOrg(ctx, "", "")
		if err == nil || !strings.Contains(err.Error(), "no active organization or project set") || !strings.Contains(err.Error(), "'org'") {
			t.Fatalf("expected a descriptive error naming 'org', got %v", err)
		}
		if suggestion == nil || suggestion.Tool != "organizations" || suggestion.Action != "list" {
			t.Errorf("expected a suggestion of organizations/list, got %+v", suggestion)
		}
		if len(*asked) != 0 {
			t.Errorf("expected no lookup with no project, got %v", *asked)
		}
	})

	t.Run("a project whose organization can't be read says to pass 'org'", func(t *testing.T) {
		noActiveState(t)
		stubProjectOwners(t, owners)
		_, _, err := resolveScopeOrg(ctx, "", "unreadable")
		if err == nil || !strings.Contains(err.Error(), `"unreadable"`) || !strings.Contains(err.Error(), "pass 'org'") {
			t.Errorf("expected an error naming the project and 'org', got %v", err)
		}
	})
}

func TestTargetOfAnOrgScopedKindIsTheOrganizationsNamespace(t *testing.T) {
	noActiveState(t)
	stubProjectOwners(t, map[string]string{"proj-a": "org-a"})
	ctx := context.Background()
	for _, r := range crudResources {
		if !r.OrgScoped {
			continue
		}
		got, _, err := r.target(ctx, RoutedInput{Org: "acme"})
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", r.Tool, err)
		}
		if want := (callTarget{Org: "acme", Namespace: "organization-acme"}); got != want {
			t.Errorf("%s: expected %+v, got %+v", r.Tool, want, got)
		}
		got, _, err = r.target(ctx, RoutedInput{Project: "proj-a"})
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", r.Tool, err)
		}
		if want := (callTarget{Org: "org-a", Namespace: "organization-org-a"}); got != want {
			t.Errorf("%s: expected a project to resolve to %+v, got %+v", r.Tool, want, got)
		}
	}
}

func TestTargetOfAProjectScopedKindIsUnchanged(t *testing.T) {
	noActiveState(t)
	ctx := context.Background()
	r := findCrudResource(t, "domains")
	got, _, err := r.target(ctx, RoutedInput{Project: "proj-a"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := (callTarget{Project: "proj-a", Namespace: "default"}); got != want {
		t.Errorf("expected %+v, got %+v", want, got)
	}
	_, suggestion, err := r.target(ctx, RoutedInput{})
	if err == nil || suggestion == nil || suggestion.Tool != "projects" {
		t.Errorf("expected the no-active-project error pointing at projects, got %v (%+v)", err, suggestion)
	}
	// An active organization is not a project: it must not stand in for one.
	t.Setenv("DATUM_ORG", "env-org")
	if _, _, err := r.target(ctx, RoutedInput{}); err == nil {
		t.Errorf("expected a project-scoped kind to still need a project with only an organization active")
	}
}

// fakeControlPlanes replaces the control plane clients with in-memory ones
// and records which control plane each call asked for.
type fakeControlPlanes struct {
	orgs     []string
	projects []string
	// projectObjects is what every project's control plane holds; set it
	// before the call that reads it.
	projectObjects []ctrlclient.Object
}

var searchQueryGVK = schema.GroupVersionKind{Group: "search.miloapis.com", Version: "v1alpha1", Kind: "ResourceSearchQuery"}

var billingAccountGVK = schema.GroupVersionKind{Group: "billing.miloapis.com", Version: "v1alpha1", Kind: "BillingAccount"}

func billingObject(gvk schema.GroupVersionKind, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

// stubControlPlanes serves orgObjects from every organization's control plane
// and, unless projectObjects is set, nothing from any project's, which is how
// the platform behaves: a project's control plane serves the billing kinds and
// holds none.
func stubControlPlanes(t *testing.T, orgObjects ...ctrlclient.Object) *fakeControlPlanes {
	t.Helper()
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{billingAccountGVK.GroupVersion(), searchQueryGVK.GroupVersion()})
	for _, r := range crudResources {
		if r.Group == "billing.miloapis.com" {
			mapper.Add(billingAccountGVK.GroupVersion().WithKind(r.Kind), meta.RESTScopeNamespace)
		}
	}
	// Served by the platform, with no tool here.
	mapper.Add(billingAccountGVK.GroupVersion().WithKind("PaymentMethod"), meta.RESTScopeNamespace)
	mapper.Add(searchQueryGVK, meta.RESTScopeRoot)
	build := func(objs ...ctrlclient.Object) ctrlclient.Client {
		return fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithRESTMapper(mapper).WithObjects(objs...).Build()
	}
	seen := &fakeControlPlanes{}
	prevOrg, prevProject := newOrgClient, newProjectClient
	newOrgClient = func(_ context.Context, name string) (ctrlclient.Client, error) {
		seen.orgs = append(seen.orgs, name)
		return build(orgObjects...), nil
	}
	newProjectClient = func(_ context.Context, name string) (ctrlclient.Client, error) {
		seen.projects = append(seen.projects, name)
		return build(seen.projectObjects...), nil
	}
	t.Cleanup(func() { newOrgClient, newProjectClient = prevOrg, prevProject })
	return seen
}

func listedNames(t *testing.T, text string) []string {
	t.Helper()
	var out struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("expected a list envelope, got %s: %v", text, err)
	}
	names := []string{}
	for _, it := range out.Items {
		names = append(names, it.Metadata.Name)
	}
	return names
}

// The bug this guards against: billingaccounts and invoices listed a project's
// "default" namespace, where there is never a billing account, so both always
// came back empty.
func TestBillingToolsReadTheOrganizationsControlPlane(t *testing.T) {
	noActiveState(t)
	t.Setenv("DATUM_TOKEN", "test-token")
	t.Setenv("DATUM_MCP_ENABLE_TOOLSETS", "billing")
	t.Setenv("DATUM_MCP_DISABLE_TOOLSETS", "")
	stubProjectOwners(t, map[string]string{"proj-a": "acme"})
	seen := stubControlPlanes(t,
		billingObject(billingAccountGVK, "organization-acme", "ba-acme"),
		// Another organization's namespace, and a "default" one: neither may
		// be listed for acme.
		billingObject(billingAccountGVK, "organization-other", "ba-other"),
		billingObject(billingAccountGVK, "default", "ba-default"),
	)
	cs := connect(t)

	for name, args := range map[string]map[string]any{
		"by org":                  {"action": "list", "org": "acme"},
		"by project":              {"action": "list", "project": "proj-a"},
		"org wins over a project": {"action": "list", "org": "acme", "project": "elsewhere"},
	} {
		t.Run(name, func(t *testing.T) {
			text, isErr := guideText(t, cs, "billingaccounts", args)
			if isErr {
				t.Fatalf("unexpected error: %s", text)
			}
			if got := listedNames(t, text); !reflect.DeepEqual(got, []string{"ba-acme"}) {
				t.Errorf("expected acme's billing account alone, got %v", got)
			}
		})
	}

	t.Run("the active project's organization", func(t *testing.T) {
		t.Setenv("DATUM_PROJECT", "proj-a")
		text, isErr := guideText(t, cs, "billingaccounts", map[string]any{"action": "list"})
		if isErr {
			t.Fatalf("unexpected error: %s", text)
		}
		if got := listedNames(t, text); !reflect.DeepEqual(got, []string{"ba-acme"}) {
			t.Errorf("expected acme's billing account alone, got %v", got)
		}
	})

	t.Run("get", func(t *testing.T) {
		text, isErr := guideText(t, cs, "billingaccounts", map[string]any{"action": "get", "org": "acme", "id": "ba-acme"})
		if isErr || !strings.Contains(text, `"namespace": "organization-acme"`) {
			t.Errorf("expected acme's billing account from its organization namespace, got: %s", text)
		}
		text, isErr = guideText(t, cs, "billingaccounts", map[string]any{"action": "get", "org": "acme", "id": "ba-other"})
		if !isErr {
			t.Errorf("expected another organization's account not to be found under acme, got: %s", text)
		}
	})

	if len(seen.projects) != 0 {
		t.Errorf("expected no call to a project control plane, got %v", seen.projects)
	}
	for _, o := range seen.orgs {
		if o != "acme" {
			t.Errorf("expected every call to go to acme's control plane, got %v", seen.orgs)
		}
	}

	t.Run("nothing active", func(t *testing.T) {
		text, isErr := guideText(t, cs, "billingaccounts", map[string]any{"action": "list"})
		if !isErr || !strings.Contains(text, "no active organization or project set") || !strings.Contains(text, `"tool": "organizations"`) {
			t.Errorf("expected an error pointing at organizations, got: %s", text)
		}
	})

	t.Run("still read-only", func(t *testing.T) {
		for _, action := range []string{"create", "update", "delete"} {
			text, isErr := guideText(t, cs, "billingaccounts", map[string]any{"action": action, "org": "acme", "id": "ba-acme"})
			if !isErr || !strings.Contains(text, "unsupported billingaccounts action") {
				t.Errorf("%s: expected the action refused, got: %s", action, text)
			}
		}
	})
}

// 'resource' stands in for a kind's dedicated tool, so it has to read a
// billing kind from the organization too; from a project it returns the same
// empty list the dedicated tools used to.
func TestResourceReadsOrgScopedKindsFromTheOrganization(t *testing.T) {
	noActiveState(t)
	t.Setenv("DATUM_TOKEN", "test-token")
	seen := stubControlPlanes(t, billingObject(billingAccountGVK, "organization-acme", "ba-acme"))
	ctx := context.Background()

	_, out, err := toolResource(ctx, nil, GenericResourceInput{
		RoutedInput: RoutedInput{Action: ActionList, Org: "acme"},
		// A namespace passed out of habit is ignored.
		Group: "billing.miloapis.com", Kind: "BillingAccount", Namespace: "default",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	list, ok := out.(map[string]any)
	if !ok || list["count"] != 1 {
		t.Fatalf("expected acme's one billing account, got %+v", out)
	}
	if !reflect.DeepEqual(seen.orgs, []string{"acme"}) || len(seen.projects) != 0 {
		t.Errorf("expected one call to acme's control plane, got orgs %v projects %v", seen.orgs, seen.projects)
	}

	// The case a caller passes can't route a billing kind back to a project.
	if !orgScopedKinds[kindKey("Billing.miloapis.com", "invoice")] {
		t.Errorf("expected the organization-scoped kinds matched case-insensitively, got %v", orgScopedKinds)
	}

	// Every kind without an organization-scoped tool keeps going to a project,
	// and 'org' is refused rather than silently ignored.
	_, out, _ = toolResource(ctx, nil, GenericResourceInput{
		RoutedInput: RoutedInput{Action: ActionList, Org: "acme", Project: "proj-a"},
		Group:       "compute.datumapis.com", Kind: "Workload", Namespace: "default",
	})
	te, ok := out.(ToolError)
	if !ok || !strings.Contains(te.Error, "'org' only applies to organization-scoped kinds") {
		t.Errorf("expected 'org' refused for a project-scoped kind, got %+v", out)
	}
}

func TestOrgScopedToolsSayWhichOrganizationTheyRead(t *testing.T) {
	t.Setenv("DATUM_MCP_ENABLE_TOOLSETS", "all")
	t.Setenv("DATUM_MCP_DISABLE_TOOLSETS", "")
	tools := listedTools(t, connect(t))
	properties := func(name string) map[string]struct{ Description string } {
		b, err := json.Marshal(tools[name].InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var s struct {
			Properties map[string]struct{ Description string } `json:"properties"`
		}
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
		return s.Properties
	}
	for _, r := range crudResources {
		if !r.OrgScoped {
			continue
		}
		tool := tools[r.Tool]
		if tool == nil {
			t.Fatalf("expected %q to be registered", r.Tool)
		}
		if strings.Contains(tool.Description, "Requires an active project") {
			t.Errorf("%s: an organization-scoped tool mustn't say it needs a project: %s", r.Tool, tool.Description)
		}
		for _, want := range []string{"belong to an organization", "'org'", "active organization", "owns the active project", "differ", "fails naming both"} {
			if !strings.Contains(tool.Description, want) {
				t.Errorf("%s: expected the description to mention %q, got: %s", r.Tool, want, tool.Description)
			}
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%s: expected a read-only annotation", r.Tool)
		}
		props := properties(r.Tool)
		if _, ok := props["org"]; !ok {
			t.Errorf("%s: expected an 'org' input", r.Tool)
		}
		if d := props["project"].Description; !strings.Contains(d, "organization that owns it") {
			t.Errorf("%s: expected 'project' to say its organization is read, got %q", r.Tool, d)
		}
	}
	if _, ok := properties("domains")["org"]; ok {
		t.Errorf("expected no 'org' input on a project-scoped tool")
	}
	if d := properties("domains")["project"].Description; !strings.Contains(d, "overrides the active project") {
		t.Errorf("expected a project-scoped tool's 'project' wording unchanged, got %q", d)
	}
	if _, ok := properties("resource")["org"]; !ok {
		t.Errorf("expected 'resource' to take 'org', for the organization-scoped kinds it stands in for")
	}
	got := instructions(t)
	for _, want := range []string{"Billing belongs to the organization", "differ they read neither"} {
		if !strings.Contains(got, want) {
			t.Errorf("expected the server instructions to say %q, got:\n%s", want, got)
		}
	}
}

// The trap this guards against: an organization saved in an earlier session
// and an active project that belongs to another. Answering from either one
// returns an organization's invoices to someone asking about the other, with
// nothing in the response to say so.
func TestBillingRefusesToGuessBetweenTwoOrganizations(t *testing.T) {
	noActiveState(t)
	t.Setenv("DATUM_TOKEN", "test-token")
	t.Setenv("DATUM_MCP_ENABLE_TOOLSETS", "billing,resource")
	t.Setenv("DATUM_MCP_DISABLE_TOOLSETS", "")
	// The active project belongs to A; the saved organization is B.
	if err := project.SetActive("proj-a"); err != nil {
		t.Fatal(err)
	}
	if err := org.SetActive("org-b"); err != nil {
		t.Fatal(err)
	}
	stubProjectOwners(t, map[string]string{"proj-a": "org-a", "proj-b": "org-b"})
	invoiceGVK := billingAccountGVK.GroupVersion().WithKind("Invoice")
	seen := stubControlPlanes(t,
		billingObject(billingAccountGVK, "organization-org-a", "ba-a"),
		billingObject(billingAccountGVK, "organization-org-b", "ba-b"),
		billingObject(invoiceGVK, "organization-org-a", "inv-a"),
		billingObject(invoiceGVK, "organization-org-b", "inv-b"),
	)
	cs := connect(t)

	cases := []struct {
		name, tool string
		base       map[string]any
		a, b       string // what organization A and B each hold
	}{
		{"billingaccounts", "billingaccounts", nil, "ba-a", "ba-b"},
		{"invoices", "invoices", nil, "inv-a", "inv-b"},
		{"resource BillingAccount", "resource", map[string]any{"group": "billing.miloapis.com", "kind": "BillingAccount"}, "ba-a", "ba-b"},
		{"resource Invoice", "resource", map[string]any{"group": "billing.miloapis.com", "kind": "Invoice", "namespace": "default"}, "inv-a", "inv-b"},
	}
	for _, c := range cases {
		args := func(extra map[string]any) map[string]any {
			out := map[string]any{}
			for k, v := range c.base {
				out[k] = v
			}
			for k, v := range extra {
				out[k] = v
			}
			return out
		}
		t.Run(c.name, func(t *testing.T) {
			for _, unqualified := range []map[string]any{{"action": "list"}, {"action": "get", "id": c.b}, {"action": "get", "id": c.a}} {
				before := len(seen.orgs)
				text, isErr := guideText(t, cs, c.tool, args(unqualified))
				if !isErr {
					t.Fatalf("%v: expected an unqualified call refused, got: %s", unqualified, text)
				}
				for _, want := range []string{
					`active organization is \"org-b\"`, `active project \"proj-a\"`, `belongs to organization \"org-a\"`,
					`org=\"org-a\"`, `org=\"org-b\"`,
				} {
					if !strings.Contains(text, want) {
						t.Errorf("%v: expected the error to say %s, got: %s", unqualified, want, text)
					}
				}
				for _, name := range []string{c.a, c.b} {
					if unqualified["id"] != name && strings.Contains(text, name) {
						t.Errorf("%v: expected neither organization's data, got: %s", unqualified, text)
					}
				}
				if len(seen.orgs) != before {
					t.Errorf("%v: expected no organization to be read, got %v", unqualified, seen.orgs[before:])
				}
			}

			for name, call := range map[string]struct {
				args map[string]any
				want string
			}{
				"org A":       {map[string]any{"action": "list", "org": "org-a"}, c.a},
				"org B":       {map[string]any{"action": "list", "org": "org-b"}, c.b},
				"A's project": {map[string]any{"action": "list", "project": "proj-a"}, c.a},
				"B's project": {map[string]any{"action": "list", "project": "proj-b"}, c.b},
			} {
				text, isErr := guideText(t, cs, c.tool, args(call.args))
				if isErr {
					t.Fatalf("%s: unexpected error: %s", name, text)
				}
				if got := listedNames(t, text); !reflect.DeepEqual(got, []string{call.want}) {
					t.Errorf("%s: expected %s alone, got %v", name, call.want, got)
				}
			}
			text, isErr := guideText(t, cs, c.tool, args(map[string]any{"action": "get", "org": "org-a", "id": c.a}))
			if isErr || !strings.Contains(text, `"namespace": "organization-org-a"`) {
				t.Errorf("expected an explicit org to get A's own object, got: %s", text)
			}
		})
	}

	// Once the two agree, an unqualified call reads that organization again.
	if err := org.SetActive("org-a"); err != nil {
		t.Fatal(err)
	}
	text, isErr := guideText(t, cs, "invoices", map[string]any{"action": "list"})
	if isErr {
		t.Fatalf("unexpected error once the organization and project agree: %s", text)
	}
	if got := listedNames(t, text); !reflect.DeepEqual(got, []string{"inv-a"}) {
		t.Errorf("expected A's invoice once the session agrees on A, got %v", got)
	}

	// A project-scoped tool is none of this check's business.
	if err := org.SetActive("org-b"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := findCrudResource(t, "domains").target(context.Background(), RoutedInput{}); err != nil {
		t.Errorf("expected a project-scoped tool unaffected by the disagreement, got %v", err)
	}
}
