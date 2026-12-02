package server

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/datum-cloud/datum-mcp/internal/api"
)

// omission is what this server never returns of one kind, on any tool: the
// fields, and the sentence that tells the model so. Without the sentence an
// agent reads a missing field as an unset one and tells a customer "no contact
// email is set".
type omission struct {
	// Fields are dotted paths from the object's root, e.g. "spec.contactInfo".
	Fields []string
	// Note says what is left out and where a person can see it. It goes in
	// the dedicated tool's description and in every object returned.
	Note string
}

// omittedByKind is keyed by kind (see kindKey) rather than set per tool,
// because the same object comes back through more than one: its dedicated
// tool, the generic 'resource' tool, and nested whole in another kind's
// results (a 'search' hit carries the resource it found; an audit log entry
// can carry the object a request returned).
//
// What this can't recognise is a fragment: an audit entry's request body for
// a patch is only the patch, and the activity feed lists field changes as
// field/old/new strings. Neither says what kind it is a piece of.
//
// BillingAccount: what billing's own assistant tools leave out, for the same
// reason. An agent needs an account's state, terms and invoices to answer
// billing questions; it never needs a person's name, email, postal address or
// tax registration, and those shouldn't sit in a model's context.
var omittedByKind = map[string]*omission{
	kindKey("billing.miloapis.com", "BillingAccount"): {
		Fields: []string{"spec.contactInfo", "spec.taxIds"},
		Note: "Billing contact details (name, email, postal address) and tax IDs are never returned here, whether or not " +
			"they are set: they are on the organization's Billing page in the Datum Cloud portal.",
	},
}

// lastAppliedAnnotation holds a copy of the whole object as it was last
// applied, omitted fields included.
const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

func omissionFor(group, kind string) *omission {
	return omittedByKind[kindKey(group, kind)]
}

// apply removes o's fields from obj, in place, and marks obj as trimmed. The
// mark is added whether or not anything was there to remove: "left out" and
// "not set" have to stay distinguishable.
func (o *omission) apply(obj map[string]any) {
	for _, f := range o.Fields {
		unstructured.RemoveNestedField(obj, strings.Split(f, ".")...)
	}
	unstructured.RemoveNestedField(obj, "metadata", "annotations", lastAppliedAnnotation)
	obj["omitted"] = map[string]any{"fields": o.Fields, "note": o.Note}
}

// scrubOmitted trims v in place: v itself when self says its kind has
// omissions, and every object of such a kind nested anywhere inside it,
// recognised by its own apiVersion and kind. The caller passes self because
// it knows what it asked the API for, which doesn't depend on the object
// saying so.
func scrubOmitted(v any, self *omission) {
	switch node := v.(type) {
	case map[string]any:
		o := self
		if o == nil {
			apiVersion, _ := node["apiVersion"].(string)
			kind, _ := node["kind"].(string)
			if kind != "" {
				group := ""
				if i := strings.Index(apiVersion, "/"); i >= 0 {
					group = apiVersion[:i]
				}
				o = omissionFor(group, kind)
			}
		}
		if o != nil {
			o.apply(node)
		}
		for _, child := range node {
			scrubOmitted(child, nil)
		}
	case []any:
		for _, child := range node {
			scrubOmitted(child, nil)
		}
	}
}

// clean is what a tool returns of obj: api.CleanObject, less anything this
// server never returns of its kind or of a kind nested in it. obj itself is
// edited where a nested field is removed, so it mustn't be used afterwards.
func (r crudResource) clean(obj *unstructured.Unstructured) map[string]any {
	out := api.CleanObject(obj)
	scrubOmitted(out, omissionFor(r.Group, r.Kind))
	return out
}

// listEnvelope is listEnvelope with every item trimmed as clean trims one.
func (r crudResource) listEnvelope(list *unstructured.UnstructuredList) map[string]any {
	env := listEnvelope(list)
	self := omissionFor(r.Group, r.Kind)
	for _, item := range env["items"].([]map[string]any) {
		scrubOmitted(item, self)
	}
	return env
}
