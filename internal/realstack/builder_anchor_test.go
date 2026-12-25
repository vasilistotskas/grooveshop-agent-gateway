//go:build realstack

package realstack

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const contactPage = "template:contact"

// An ADMIN's app edits the contact page around its form, the page's working
// part: Django refuses its removal, hiding and repetition, each time with a
// reason and what to do instead and nothing saved, and lets the form move among
// the sections added around it.
func TestAnAppKeepsThePagesWorkingPart(t *testing.T) {
	staffMember(t, "anchor-owner@realstack.test", "owner")
	managePy(t, fmt.Sprintf(`
from django_tenants.utils import (
    get_public_schema_name, schema_context, tenant_context)
from builder.services import drafts
from builder.services.review import current_catalogue
from tenant.auth_backends import PlatformStaffBackend
from tenant.models import Tenant
from user.models import UserAccount
with schema_context(get_public_schema_name()):
    person = PlatformStaffBackend().get_user(
        UserAccount.objects.get(email=%q).pk)
with tenant_context(Tenant.objects.get(schema_name="demostore")):
    drafts.save_draft(person, key=%q,
        draft=current_catalogue().template_defaults["contact"], i18n={},
        expected_revision=0)
`, "anchor-owner@realstack.test", contactPage))
	s, _ := builderSession(t, "anchor-admin@realstack.test", builderScopes)

	page := getPage(t, s, contactPage)
	start := revisionOf(t, page)
	require.Len(t, page["sections"], 1)
	form := page["sections"].([]any)[0].(map[string]any)
	assert.Equal(t, "contact_form", form["type"])
	assert.Equal(t, []any{"contact"}, form["anchorOf"])
	id := form["id"].(string)

	for code, attempt := range map[string]struct {
		tool string
		args map[string]any
	}{
		"anchor_missing": {"remove_section", map[string]any{"id": id}},
		"anchor_hidden": {"update_section",
			map[string]any{"id": id, "disabled": true}},
		"anchor_repeated": {"add_section",
			map[string]any{"type": "contact_form"}},
	} {
		attempt.args["page"], attempt.args["revision"] = contactPage, start
		refused := errorText(t, call(t, s, attempt.tool, attempt.args))
		assert.Contains(t, refused, `"code":"`+code+`"`)
		assert.Contains(t, refused, "contact_form")
		assert.Contains(t, refused, "the page's working part")
	}
	assert.Equal(t, start, revisionOf(t, getPage(t, s, contactPage)),
		"a refused change saved nothing")

	added := structured(t, call(t, s, "add_section", map[string]any{
		"page": contactPage, "revision": start, "type": "faq",
		"texts": map[string]any{"/heading": byLanguage("Ερωτήσεις", "Questions")},
		"blocks": []any{map[string]any{
			"type": "faq_item",
			"texts": map[string]any{
				"/question": byLanguage("Πότε απαντάτε;", "When do you answer?"),
				"/answer":   byLanguage("Σε μία μέρα.", "Within a day."),
			},
		}},
	}))
	faq := added["node"].(map[string]any)["id"].(string)
	order := func(page map[string]any) []any {
		var ids []any
		for _, section := range page["sections"].([]any) {
			ids = append(ids, section.(map[string]any)["id"])
		}
		return ids
	}
	moved := structured(t, call(t, s, "move_section", map[string]any{
		"page": contactPage, "revision": revisionOf(t, added),
		"id": id, "to": 1,
	}))
	page = getPage(t, s, contactPage)
	assert.Greater(t, revisionOf(t, page), revisionOf(t, added))
	assert.Equal(t, []any{faq, id}, order(page))
	moved = structured(t, call(t, s, "move_section", map[string]any{
		"page": contactPage, "revision": revisionOf(t, moved),
		"id": id, "to": 0,
	}))

	page = getPage(t, s, contactPage)
	assert.Equal(t, revisionOf(t, moved), revisionOf(t, page))
	assert.Equal(t, []any{id, faq}, order(page))
}
