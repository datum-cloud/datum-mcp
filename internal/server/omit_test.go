package server

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// What a billing account's personal details look like in the fixture. None of
// these values may appear anywhere in a response.
var billingAccountSecrets = []string{
	"Ada Lovelace",               // contactInfo.name
	"ada@analytical.example",     // contactInfo.email
	"Analytical Engines Ltd",     // contactInfo.businessName
	"ap@analytical.example",      // contactInfo.invoiceEmails
	"12 St James's Square",       // contactInfo.address.line1
	"SW1Y 4JH",                   // contactInfo.address.postalCode
	"GB123456789",                // taxIds[].value
	"contactInfo",                // the fields themselves, bar the note naming them
	"taxIds",                     //
	"last-applied-configuration", // the annotation that carries a copy
}

// detailedBillingAccount is a BillingAccount as the API stores one: contact
// details, tax IDs, and a last-applied annotation holding a copy of both.
func detailedBillingAccount(namespace, name string) *unstructured.Unstructured {
	u := billingObject(billingAccountGVK, namespace, name)
	spec := map[string]any{
		"currencyCode": "USD",
		"contactInfo": map[string]any{
			"name":          "Ada Lovelace",
			"email":         "ada@analytical.example",
			"businessName":  "Analytical Engines Ltd",
			"invoiceEmails": []any{"ap@analytical.example"},
			"address": map[string]any{
				"line1": "12 St James's Square", "city": "London", "postalCode": "SW1Y 4JH", "country": "GB",
			},
		},
		"taxIds":                  []any{map[string]any{"type": "gb_vat", "value": "GB123456789"}},
		"defaultPaymentMethodRef": map[string]any{"name": "pm-amex"},
	}
	u.Object["spec"] = spec
	u.Object["status"] = map[string]any{"phase": "Ready"}
	applied, _ := json.Marshal(map[string]any{"spec": spec})
	u.SetAnnotations(map[string]string{
		lastAppliedAnnotation:        string(applied),
		"kubernetes.io/display-name": "Engines",
	})
	return u
}

// assertTrimmed fails if text carries any of the fixture's personal details,
// or lost what an agent needs, or doesn't say what was left out.
func assertTrimmed(t *testing.T, text string) {
	t.Helper()
	// The note names the fields; everything else in the response mustn't.
	body := strings.ReplaceAll(text, `"spec.contactInfo"`, "")
	body = strings.ReplaceAll(body, `"spec.taxIds"`, "")
	for _, secret := range billingAccountSecrets {
		if strings.Contains(body, secret) {
			t.Errorf("expected %q to be left out, got:\n%s", secret, text)
		}
	}
	for _, want := range []string{
		`"currencyCode": "USD"`, `"phase": "Ready"`, `"pm-amex"`, `"kubernetes.io/display-name": "Engines"`, // kept
		`"omitted"`, `"spec.contactInfo"`, `"spec.taxIds"`, "never returned here", "Billing page in the Datum Cloud portal",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("expected %q in the response, got:\n%s", want, text)
		}
	}
}

// A billing account's contact details and tax IDs don't reach the model on any
// path that returns one: the dedicated tool, or the generic one.
func TestBillingAccountsComeBackWithoutPersonalDetails(t *testing.T) {
	noActiveState(t)
	t.Setenv("DATUM_TOKEN", "test-token")
	t.Setenv("DATUM_MCP_ENABLE_TOOLSETS", "billing,resource")
	t.Setenv("DATUM_MCP_DISABLE_TOOLSETS", "")
	stubControlPlanes(t, detailedBillingAccount("organization-acme", "ba-acme"))
	cs := connect(t)
	generic := map[string]any{"org": "acme", "group": "billing.miloapis.com", "kind": "BillingAccount"}
	with := func(base map[string]any, extra map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}

	for name, call := range map[string]struct {
		tool string
		args map[string]any
	}{
		"billingaccounts get":  {"billingaccounts", map[string]any{"org": "acme", "action": "get", "id": "ba-acme"}},
		"billingaccounts list": {"billingaccounts", map[string]any{"org": "acme", "action": "list"}},
		"resource get":         {"resource", with(generic, map[string]any{"action": "get", "id": "ba-acme"})},
		"resource list":        {"resource", with(generic, map[string]any{"action": "list"})},
	} {
		t.Run(name, func(t *testing.T) {
			text, isErr := guideText(t, cs, call.tool, call.args)
			if isErr {
				t.Fatalf("unexpected error: %s", text)
			}
			if !strings.Contains(text, "ba-acme") {
				t.Fatalf("expected the account itself, got:\n%s", text)
			}
			assertTrimmed(t, text)
		})
	}

	// The case a caller passes to 'resource' can't step around the trimming.
	if omissionFor("Billing.miloapis.com", "billingaccount") == nil {
		t.Errorf("expected the omission looked up case-insensitively")
	}
}

// An account with no contact details still says they are left out: an agent
// must not read "left out" as "not set" either way round.
func TestOmissionIsMarkedEvenWhenNothingWasSet(t *testing.T) {
	obj := billingObject(billingAccountGVK, "organization-acme", "ba-bare")
	out := crudResource{Group: "billing.miloapis.com", Kind: "BillingAccount"}.clean(obj)
	omitted, ok := out["omitted"].(map[string]any)
	if !ok || !reflect.DeepEqual(omitted["fields"], []string{"spec.contactInfo", "spec.taxIds"}) {
		t.Errorf("expected the omitted fields named on a bare account, got %+v", out)
	}
	if note, _ := omitted["note"].(string); !strings.Contains(note, "whether or not they are set") {
		t.Errorf("expected the note to say set-or-not, got %q", note)
	}
	// Kinds with nothing to leave out are returned unmarked.
	if out := (crudResource{Group: "billing.miloapis.com", Kind: "Invoice"}).clean(billingObject(billingAccountGVK.GroupVersion().WithKind("Invoice"), "organization-acme", "inv-1")); out["omitted"] != nil {
		t.Errorf("expected no omission mark on an Invoice, got %+v", out)
	}
}

// A billing account nested in another kind's results is trimmed too: a search
// hit carries the whole resource, and so can an audit log entry.
func TestBillingAccountsNestedInOtherResultsAreTrimmed(t *testing.T) {
	noActiveState(t)
	t.Setenv("DATUM_TOKEN", "test-token")
	t.Setenv("DATUM_MCP_ENABLE_TOOLSETS", "search")
	t.Setenv("DATUM_MCP_DISABLE_TOOLSETS", "")
	query := &unstructured.Unstructured{}
	query.SetGroupVersionKind(searchQueryGVK)
	query.SetName("accounts")
	query.Object["spec"] = map[string]any{"query": "engines"}
	query.Object["status"] = map[string]any{"results": []any{
		map[string]any{"relevanceScore": 0.9, "resource": detailedBillingAccount("organization-acme", "ba-acme").Object},
		// An audit entry's shape: the object under another key, deeper.
		map[string]any{"audit": map[string]any{"responseObject": detailedBillingAccount("organization-acme", "ba-audit").Object}},
	}}
	seen := stubControlPlanes(t)
	seen.projectObjects = []ctrlclient.Object{query}

	text, isErr := guideText(t, connect(t), "search", map[string]any{"project": "proj-a", "action": "get", "id": "accounts"})
	if isErr {
		t.Fatalf("unexpected error: %s", text)
	}
	if !strings.Contains(text, "ba-acme") || !strings.Contains(text, "ba-audit") {
		t.Fatalf("expected both nested accounts, got:\n%s", text)
	}
	assertTrimmed(t, text)
	if got := strings.Count(text, `"omitted"`); got != 2 {
		t.Errorf("expected each nested account marked, and the query itself not, got %d marks:\n%s", got, text)
	}
}

func TestBillingAccountsToolSaysWhatItLeavesOut(t *testing.T) {
	t.Setenv("DATUM_MCP_ENABLE_TOOLSETS", "billing")
	t.Setenv("DATUM_MCP_DISABLE_TOOLSETS", "")
	tools := listedTools(t, connect(t))
	d := tools["billingaccounts"].Description
	for _, want := range []string{"contact details", "tax IDs", "never returned", "Billing page in the Datum Cloud portal"} {
		if !strings.Contains(d, want) {
			t.Errorf("expected the billingaccounts description to mention %q, got: %s", want, d)
		}
	}
	if d := tools["invoices"].Description; strings.Contains(d, "never returned") {
		t.Errorf("expected no omission note on a tool that leaves nothing out, got: %s", d)
	}
	// Every kind with an omission says what and where.
	for key, o := range omittedByKind {
		if len(o.Fields) == 0 || o.Note == "" {
			t.Errorf("%s: an omission needs its fields and a note for the model", key)
		}
	}
}

// PaymentMethod has no tool here on purpose, and 'resource' mustn't be a way
// round that: it reads an organization only for a kind with an
// organization-scoped tool, and payment methods exist nowhere else.
func TestResourceCannotReadPaymentMethodsFromAnOrganization(t *testing.T) {
	noActiveState(t)
	t.Setenv("DATUM_TOKEN", "test-token")
	t.Setenv("DATUM_ORG", "acme")
	paymentMethodGVK := billingAccountGVK.GroupVersion().WithKind("PaymentMethod")
	seen := stubControlPlanes(t, billingObject(paymentMethodGVK, "organization-acme", "pm-amex"))
	ctx := context.Background()

	for _, r := range crudResources {
		if r.Kind == "PaymentMethod" {
			t.Fatalf("%s: PaymentMethod isn't meant to have a tool; see the note on the billing registrations", r.Tool)
		}
	}
	if orgScopedKinds[kindKey("billing.miloapis.com", "PaymentMethod")] {
		t.Fatalf("expected PaymentMethod not to be read from an organization")
	}

	// Naming the organization is refused outright.
	_, out, _ := toolResource(ctx, nil, GenericResourceInput{
		RoutedInput: RoutedInput{Action: ActionList, Org: "acme"},
		Group:       "billing.miloapis.com", Kind: "PaymentMethod", Namespace: "organization-acme",
	})
	if te, ok := out.(ToolError); !ok || !strings.Contains(te.Error, "'org' only applies to organization-scoped kinds") {
		t.Errorf("expected 'org' refused for PaymentMethod, got %+v", out)
	}

	// Without it the call goes to a project, which holds none, whatever
	// namespace is asked for and whichever organization is active.
	for _, namespace := range []string{"organization-acme", "default"} {
		_, out, _ = toolResource(ctx, nil, GenericResourceInput{
			RoutedInput: RoutedInput{Action: ActionList, Project: "proj-a"},
			Group:       "billing.miloapis.com", Kind: "PaymentMethod", Namespace: namespace,
		})
		if list, ok := out.(map[string]any); !ok || list["count"] != 0 {
			t.Errorf("namespace %s: expected an empty list from the project, got %+v", namespace, out)
		}
		_, out, _ = toolResource(ctx, nil, GenericResourceInput{
			RoutedInput: RoutedInput{Action: ActionGet, Project: "proj-a", ID: "pm-amex"},
			Group:       "billing.miloapis.com", Kind: "PaymentMethod", Namespace: namespace,
		})
		if _, ok := out.(ToolError); !ok {
			t.Errorf("namespace %s: expected get to find nothing in the project, got %+v", namespace, out)
		}
	}
	if len(seen.orgs) != 0 {
		t.Errorf("expected no call to reach an organization's control plane, got %v", seen.orgs)
	}
	if len(seen.projects) == 0 {
		t.Errorf("expected the calls to go to the project's control plane")
	}
}
