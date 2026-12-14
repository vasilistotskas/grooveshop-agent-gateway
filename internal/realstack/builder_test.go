//go:build realstack

package realstack

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The page-builder draft tools on /mcp/admin against a real Django, whose
// builder checks every save against the storefront's catalogue
// (storefrontURL): what an AI app may change, that its work lands as a
// draft credited to the app, and that none of it reaches the shoppers.

// homePage is the document every new store is seeded with.
const homePage = "template:home"

// faqPage is the page the app edits, which a person made and released.
// Not the seeded home page until django#873 ships: it holds the offers and
// loyalty blocks, whose features are off here, and Django refuses every
// app write on a draft that holds any such block (feature_disabled), its
// removal included, because it checks the draft it replaces too.
const (
	faqSlug = "realstack-faq"
	faqPage = "page:" + faqSlug
)

var builderScopes = []string{"admin:builder:read", "admin:builder:write"}

// builderSession signs a new ADMIN in and connects an AI app granted
// scopes. It returns the session and the app's token.
func builderSession(
	t *testing.T, email string, scopes []string,
) (*mcp.ClientSession, string) {
	t.Helper()
	staffMember(t, email, "admin")
	c := browser(t)
	server, clientID := staffClient(t)
	v := verifier(t)
	resp, page := staffSignIn(t, c,
		staffAuthorizeURL(server, clientID, v), email)
	require.Equal(t, http.StatusOK, resp.StatusCode, tail(page))
	token := grant(t, c, server, clientID, v, resp, page, scopes)
	return connectAdmin(t, token), token
}

// storeAPI calls Django on the store's API host, as the storefront or an
// app holding token would, and returns the status and the body.
func storeAPI(
	t *testing.T, method, route, token string, body any,
) (int, string) {
	t.Helper()
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(t.Context(), method,
		"https://"+apiHost+"/api/v1"+route, payload)
	require.NoError(t, err)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := browser(t).Do(req)
	require.NoError(t, err)
	return resp.StatusCode, read(t, resp)
}

// personPublishesPage has a new OWNER of the store make the empty page key
// and release it, through the services the editor's routes call.
func personPublishesPage(t *testing.T, email, key string) {
	t.Helper()
	staffMember(t, email, "owner")
	managePy(t, fmt.Sprintf(`
from django_tenants.utils import (
    get_public_schema_name, schema_context, tenant_context)
from builder.services import drafts, publishing
from tenant.auth_backends import PlatformStaffBackend
from tenant.models import Tenant
from user.models import UserAccount
with schema_context(get_public_schema_name()):
    person = PlatformStaffBackend().get_user(
        UserAccount.objects.get(email=%q).pk)
with tenant_context(Tenant.objects.get(schema_name="demostore")):
    page = drafts.save_draft(person, key=%q,
        draft={"sections": {}, "order": []}, i18n={}, expected_revision=0)
    publishing.publish(person, keys=[%q],
        reviewed={%q: page.draft_revision}, note="Made by a person")
`, email, key, key, key))
}

func revisionOf(t *testing.T, out map[string]any) int64 {
	t.Helper()
	rev, ok := out["revision"].(float64)
	require.True(t, ok, "no revision in %v", out)
	return int64(rev)
}

// untrustedText is the text of a {untrusted, source, text} value.
func untrustedText(t *testing.T, v any) string {
	t.Helper()
	marked, ok := v.(map[string]any)
	require.True(t, ok, "not a marked text: %v", v)
	assert.Equal(t, true, marked["untrusted"])
	text, _ := marked["text"].(string)
	return text
}

// sectionOf is the section id in a get_page outline, or nil.
func sectionOf(outline map[string]any, id string) map[string]any {
	for _, s := range outline["sections"].([]any) {
		if section := s.(map[string]any); section["id"] == id {
			return section
		}
	}
	return nil
}

func getPage(t *testing.T, s *mcp.ClientSession, key string) map[string]any {
	t.Helper()
	return structured(t, call(t, s, "get_page", map[string]any{"page": key}))
}

func byLanguage(el, en string) map[string]string {
	return map[string]string{"el": el, "en": en}
}

// textsIn is every string value of a JSON body, decoded, one a line: a
// text checked against it is found however the body escapes it.
func textsIn(t *testing.T, body string) string {
	t.Helper()
	var doc any
	require.NoError(t, json.Unmarshal([]byte(body), &doc), body)
	var texts []string
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			texts = append(texts, v)
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			for _, item := range v {
				walk(item)
			}
		}
	}
	walk(doc)
	return strings.Join(texts, "\n")
}

// An ADMIN's app reads a page a person released, adds a section, writes its
// texts in both languages and its settings, shares a preview and
// restores the page, every change a draft credited to the app. A write on
// an old revision is refused once, and no tool publishes: Django refuses
// the app's token a release.
func TestAnAppEditsAPageDraftAndNeverPublishes(t *testing.T) {
	personPublishesPage(t, "builder-owner@realstack.test", faqPage)
	s, token := builderSession(t, "builder-admin@realstack.test",
		builderScopes)

	tools, err := s.ListTools(t.Context(), nil)
	require.NoError(t, err)
	for _, tool := range tools.Tools {
		assert.NotContains(t, tool.Name, "publish")
	}

	page := getPage(t, s, faqPage)
	start := revisionOf(t, page)
	assert.Equal(t, "el", page["defaultLanguage"])
	// The real stack's store serves its default alone (no
	// available_locales): a text is owed in Greek, and English may be
	// written, never required (#239).
	assert.Equal(t, []any{"el"}, page["languages"])
	assert.Equal(t, []any{"en"}, page["optionalLanguages"])
	assert.Empty(t, page["sections"], "the page as its person released it")

	var offered []string
	for _, b := range structured(t, call(t, s, "list_blocks",
		map[string]any{"page": faqPage}))["blocks"].([]any) {
		offered = append(offered, b.(map[string]any)["type"].(string))
	}
	require.Contains(t, offered, "faq")
	assert.NotNil(t, structured(t, call(t, s, "find_media",
		map[string]any{}))["assets"], "the library answers, empty or not")

	question := byLanguage("Πότε φτάνει η παραγγελία;",
		"When does my order arrive?")
	answer := byLanguage("Σε δύο εργάσιμες.", "In two working days.")
	added := structured(t, call(t, s, "add_section", map[string]any{
		"page": faqPage, "revision": start, "type": "faq",
		"texts": map[string]any{"/heading": byLanguage("Ερωτήσεις", "Questions")},
		"blocks": []any{map[string]any{
			"type": "faq_item",
			"texts": map[string]any{
				"/question": question, "/answer": answer,
			},
		}},
	}))
	added1 := revisionOf(t, added)
	require.Greater(t, added1, start)
	faq := added["node"].(map[string]any)["id"].(string)
	require.NotEmpty(t, faq)

	heading := byLanguage("Συχνές ερωτήσεις", "Frequently asked")
	texts := structured(t, call(t, s, "set_texts", map[string]any{
		"page": faqPage, "revision": added1, "id": faq,
		"texts": map[string]any{"/heading": heading},
	}))
	texted := revisionOf(t, texts)
	require.Greater(t, texted, added1)

	updated := revisionOf(t, structured(t, call(t, s, "update_section",
		map[string]any{
			"page": faqPage, "revision": texted, "id": faq,
			"settings": map[string]any{"surface": "muted"},
		})))
	require.Greater(t, updated, texted)

	// The revision of two saves ago: Django refuses it, and the gateway
	// reports that once instead of writing on the revision it now reads.
	stale := errorText(t, call(t, s, "set_texts", map[string]any{
		"page": faqPage, "revision": added1, "id": faq,
		"texts": map[string]any{"/heading": map[string]any{"en": "Stale"}},
	}))
	assert.Contains(t, stale, `"code":"revision_conflict"`)
	assert.Contains(t, stale, fmt.Sprintf("revision %d", updated))

	page = getPage(t, s, faqPage)
	assert.Equal(t, updated, revisionOf(t, page), "nothing was retried")
	section := sectionOf(page, faq)
	require.NotNil(t, section, "the section is in the draft")
	assert.Equal(t, "muted", section["settings"].(map[string]any)["surface"])
	sectionTexts := section["texts"].(map[string]any)["/heading"].(map[string]any)
	assert.Equal(t, heading["el"], untrustedText(t, sectionTexts["el"]))
	assert.Equal(t, heading["en"], untrustedText(t, sectionTexts["en"]))
	// The section's blocks hold its parts too (its contact button, a slot
	// of its own since storefront#627): the questions are the blocks
	// without a slot.
	var items []any
	for _, block := range section["blocks"].([]any) {
		if _, part := block.(map[string]any)["slot"]; !part {
			items = append(items, block)
		}
	}
	require.Len(t, items, 1)
	itemTexts := items[0].(map[string]any)["texts"].(map[string]any)
	assert.Equal(t, question["en"],
		untrustedText(t, itemTexts["/question"].(map[string]any)["en"]))

	versions := structured(t, call(t, s, "list_versions",
		map[string]any{"page": faqPage}))["versions"].([]any)
	require.NotEmpty(t, versions)
	newest := versions[0].(map[string]any)
	assert.Equal(t, staffAppName, untrustedText(t, newest["agent"]),
		"the app's save is credited to the app")
	var before int64
	for _, v := range versions {
		if version := v.(map[string]any); version["agent"] == nil {
			before = int64(version["number"].(float64))
			break
		}
	}
	require.NotZero(t, before, "a version from before the app: %v", versions)

	checked := structured(t, call(t, s, "check_page",
		map[string]any{"pages": []string{faqPage}}))
	assert.Contains(t, checked["changed"], faqPage)

	link := structured(t, call(t, s, "preview_link", map[string]any{
		"pages": []any{map[string]any{"page": faqPage, "revision": updated}},
	}))
	shared, err := url.Parse(link["url"].(string))
	require.NoError(t, err)
	assert.Equal(t, storeHost, shared.Host)
	assert.Equal(t, faqSlug, shared.Query().Get("page"))
	require.True(t, strings.HasPrefix(shared.Path, "/_builder/preview/"),
		shared.Path)
	share := path.Base(shared.Path)
	// Opened as the storefront's share page opens it: anyone holding the
	// link sees the draft. The store serves Greek alone, so a read asking
	// for English is answered in Greek (django #954), and the English text
	// the app wrote shows nowhere until the store serves English.
	for _, locale := range []string{"el", "en"} {
		status, body := storeAPI(t, http.MethodGet, "/builder/preview/"+
			share+"/"+faqSlug+"?locale="+locale, "", nil)
		require.Equal(t, http.StatusOK, status, body)
		assert.Contains(t, body, `"locale":"el"`, locale)
		shown := textsIn(t, body)
		for _, text := range []map[string]string{question, answer, heading} {
			assert.Contains(t, shown, text["el"], locale)
			assert.NotContains(t, shown, text["en"], locale)
		}
	}
	// The shoppers still see the release.
	status, body := storeAPI(t, http.MethodGet,
		"/builder/published/"+faqSlug, "", nil)
	require.Equal(t, http.StatusOK, status, body)
	shown := textsIn(t, body)
	for _, text := range []map[string]string{question, answer, heading} {
		assert.NotContains(t, shown, text["el"])
	}

	status, body = storeAPI(t, http.MethodPost, "/builder/publish", token,
		map[string]any{
			"documents": []string{faqPage},
			"note":      "Released by the app",
			"revisions": map[string]int64{faqPage: updated},
		})
	assert.Equal(t, http.StatusForbidden, status, body)
	assert.Contains(t, body, "agent_cannot_publish")

	restored := revisionOf(t, structured(t, call(t, s, "restore_version",
		map[string]any{
			"page": faqPage, "revision": updated, "number": before,
		})))
	require.Greater(t, restored, updated)
	page = getPage(t, s, faqPage)
	assert.Equal(t, restored, revisionOf(t, page))
	assert.Nil(t, sectionOf(page, faq), "the page is as it was")
	newest = structured(t, call(t, s, "list_versions",
		map[string]any{"page": faqPage}))["versions"].([]any)[0].(map[string]any)
	assert.Equal(t, "restore", newest["kind"])
	assert.Equal(t, staffAppName, untrustedText(t, newest["agent"]))
}

// The draft view (internal/adminmcp/draft_view.html) through the real
// gateway and Django: the page tools name it, the store serves it with its
// own origin as the one frame it may show, and its Undo (the version before
// the app's newest, restored with the write's revision) takes back exactly
// the app's last write. Sent again once the draft moved on, it is refused.
func TestTheDraftViewUndoesExactlyTheAppsWrite(t *testing.T) {
	const undoPage = "page:realstack-undo"
	const view = "ui://admin/draft-preview"
	personPublishesPage(t, "undo-owner@realstack.test", undoPage)
	s, _ := builderSession(t, "undo-admin@realstack.test",
		builderScopes)

	tools, err := s.ListTools(t.Context(), nil)
	require.NoError(t, err)
	named := map[string]bool{}
	for _, tool := range tools.Tools {
		if ui, ok := tool.Meta["ui"].(map[string]any); ok {
			named[tool.Name] = ui["resourceUri"] == view
		}
	}
	assert.Equal(t, map[string]bool{"preview_link": true, "create_page": true,
		"add_section":    true,
		"update_section": true, "move_section": true, "remove_section": true,
		"set_texts": true, "set_theme": true, "restore_version": true}, named)

	read, err := s.ReadResource(t.Context(),
		&mcp.ReadResourceParams{URI: view})
	require.NoError(t, err)
	require.Len(t, read.Contents, 1)
	assert.Equal(t, "text/html;profile=mcp-app", read.Contents[0].MIMEType)
	csp := read.Contents[0].Meta["ui"].(map[string]any)["csp"]
	assert.Equal(t, map[string]any{
		"frameDomains": []any{"https://" + storeHost},
	}, csp)

	start := revisionOf(t, getPage(t, s, undoPage))
	added := structured(t, call(t, s, "add_section", map[string]any{
		"page": undoPage, "revision": start, "type": "faq",
		"texts": map[string]any{"/heading": byLanguage("Ερωτήσεις", "Questions")},
		"blocks": []any{map[string]any{
			"type": "faq_item",
			"texts": map[string]any{
				"/question": byLanguage("Ερώτηση;", "Question?"),
				"/answer":   byLanguage("Απάντηση.", "Answer."),
			},
		}},
	}))
	faq := added["node"].(map[string]any)["id"].(string)
	before := added["node"].(map[string]any)["settings"].(map[string]any)["surface"]
	require.NotEqual(t, "muted", before)
	written := revisionOf(t, structured(t, call(t, s, "update_section",
		map[string]any{
			"page": undoPage, "revision": revisionOf(t, added), "id": faq,
			"settings": map[string]any{"surface": "muted"},
		})))

	// Undo as the view runs it.
	versions := structured(t, call(t, s, "list_versions",
		map[string]any{"page": undoPage}))["versions"].([]any)
	require.GreaterOrEqual(t, len(versions), 2, "%v", versions)
	newest := versions[0].(map[string]any)
	assert.Equal(t, "checkpoint", newest["kind"])
	assert.Equal(t, staffAppName, untrustedText(t, newest["agent"]))
	replaced := int64(versions[1].(map[string]any)["number"].(float64))
	undone := revisionOf(t, structured(t, call(t, s, "restore_version",
		map[string]any{
			"page": undoPage, "revision": written, "number": replaced,
		})))
	require.Greater(t, undone, written)

	page := getPage(t, s, undoPage)
	section := sectionOf(page, faq)
	require.NotNil(t, section, "the section the earlier write added stays")
	assert.Equal(t, before, section["settings"].(map[string]any)["surface"],
		"only the last write was taken back")

	again := errorText(t, call(t, s, "restore_version", map[string]any{
		"page": undoPage, "revision": written, "number": replaced,
	}))
	assert.Contains(t, again, `"code":"revision_conflict"`)
	assert.Equal(t, undone, revisionOf(t, getPage(t, s, undoPage)))
}

// A STAFF member's app may read the pages and never write them, and an
// ADMIN's app not granted the write scope may not either: the gateway
// refuses both, and nothing is written.
func TestABuilderWriteNotOpenToTheAppIsRefused(t *testing.T) {
	staffMember(t, "builder-staff@realstack.test", "staff")
	c := browser(t)
	server, clientID := staffClient(t)
	v := verifier(t)
	resp, consent := staffSignIn(t, c, staffAuthorizeURL(server, clientID, v),
		"builder-staff@realstack.test")
	require.Equal(t, http.StatusOK, resp.StatusCode, tail(consent))
	assert.Contains(t, consent, `value="admin:builder:read"`)
	assert.NotContains(t, consent, `value="admin:builder:write"`,
		"a STAFF role is never offered page edits")
	staffApp := connectAdmin(t, grant(t, c, server, clientID, v, resp,
		consent, []string{"admin:builder:read"}))
	adminApp, _ := builderSession(t, "builder-reader@realstack.test",
		[]string{"admin:builder:read"})

	for app, code := range map[*mcp.ClientSession]string{
		staffApp: "not_allowed", adminApp: "not_granted",
	} {
		rev := revisionOf(t, getPage(t, app, homePage))
		refused := errorText(t, call(t, app, "add_section", map[string]any{
			"page": homePage, "revision": rev, "type": "faq",
		}))
		assert.Contains(t, refused, `"code":"`+code+`"`)
		assert.Equal(t, rev, revisionOf(t, getPage(t, app, homePage)))
	}
}

// toolAnswer is what /mcp/admin answers a tools/call: its HTTP status
// and, on 200, whether the result is a tool error and its text.
type toolAnswer struct {
	status  int
	isError bool
	text    string
}

// answerOf reads and closes resp.
func answerOf(resp *http.Response) (toolAnswer, error) {
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return toolAnswer{}, err
	}
	answer := toolAnswer{status: resp.StatusCode, text: string(body)}
	if resp.StatusCode != http.StatusOK {
		return answer, nil
	}
	var rpc struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &rpc); err != nil {
		return toolAnswer{}, fmt.Errorf("%w: %s", err, body)
	}
	answer.isError = rpc.Result.IsError
	if len(rpc.Result.Content) > 0 {
		answer.text = rpc.Result.Content[0].Text
	}
	return answer, nil
}

// A store that switches staff AI access off cuts a connected app at the
// next call: Django answers 404, and the gateway answers access_off, or
// 404 once it has read the switch itself.
func TestAccessSwitchedOffCutsAConnectedApp(t *testing.T) {
	s, token := builderSession(t, "builder-cut@realstack.test",
		builderScopes)
	getPage(t, s, homePage)

	managePy(t, staffAIAccess(false))
	// Deferred, not a cleanup: a cleanup runs with the test's context
	// already canceled.
	defer func() {
		managePy(t, staffAIAccess(true))
		// The gateway may have read the switch while it was off, and keeps
		// that for tenantCacheTTL: wait it out, so the tests after this one
		// find access on.
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			req, err := adminToolRequest(t.Context(), token, "whoami",
				map[string]any{})
			if !assert.NoError(c, err) {
				return
			}
			resp, err := client.Do(req)
			if !assert.NoError(c, err) {
				return
			}
			answer, err := answerOf(resp)
			if !assert.NoError(c, err) {
				return
			}
			assert.Equal(c, http.StatusOK, answer.status, answer.text)
			assert.False(c, answer.isError, answer.text)
		}, tenantCacheTTL+30*time.Second, 2*time.Second)
	}()

	status, body := storeAPI(t, http.MethodGet,
		"/builder/documents/"+homePage, token, nil)
	assert.Equal(t, http.StatusNotFound, status, body)

	answer, err := answerOf(adminToolCall(t, token, "get_page",
		map[string]any{"page": homePage}))
	require.NoError(t, err)
	if answer.status == http.StatusNotFound {
		t.Log("the gateway had read the switch: /mcp/admin answered 404")
		return
	}
	t.Log("the gateway still held access on: the tool answered")
	require.Equal(t, http.StatusOK, answer.status, answer.text)
	require.True(t, answer.isError, answer.text)
	assert.Contains(t, answer.text, `"code":"access_off"`)
}

// An ADMIN's app makes a page the store does not have: its title and first
// sections are saved as a draft against revision 0 and read back, the key
// is then taken, and nothing is released (check_page still lists it as
// changed, and Django answers a person's publish only).
func TestAnAppCreatesAPageAsADraft(t *testing.T) {
	const key = "page:realstack-new"
	s, _ := builderSession(t, "create-admin@realstack.test", builderScopes)

	tools, err := s.ListTools(t.Context(), nil)
	require.NoError(t, err)
	var described string
	for _, tool := range tools.Tools {
		if tool.Name == "create_page" {
			described = tool.Description
		}
	}
	require.NotEmpty(t, described, "create_page is offered to an ADMIN's app")

	title := byLanguage("Νέα σελίδα", "New page")
	created := structured(t, call(t, s, "create_page", map[string]any{
		"key": key, "title": title,
		"sections": []any{map[string]any{
			"type":  "faq",
			"texts": map[string]any{"/heading": byLanguage("Ερωτήσεις", "Questions")},
			"blocks": []any{map[string]any{
				"type": "faq_item",
				"texts": map[string]any{
					"/question": byLanguage("Πότε;", "When?"),
					"/answer":   byLanguage("Αύριο.", "Tomorrow."),
				},
			}},
		}},
	}))
	assert.Equal(t, key, created["page"])
	assert.Equal(t, "/realstack-new", created["path"])
	revision := revisionOf(t, created)
	require.Positive(t, revision)
	require.Len(t, created["sections"], 1)

	page := getPage(t, s, key)
	assert.Equal(t, revision, revisionOf(t, page))
	require.Len(t, page["sections"], 1)
	titles := page["texts"].(map[string]any)["/seoTitle"].(map[string]any)
	assert.Equal(t, title["el"], untrustedText(t, titles["el"]))

	taken := errorText(t, call(t, s, "create_page", map[string]any{
		"key": key, "title": title}))
	assert.Contains(t, taken, `"code":"conflict"`)
	assert.Contains(t, taken, "already exists")
	assert.Equal(t, revision, revisionOf(t, getPage(t, s, key)),
		"a taken key changes nothing")

	checked := structured(t, call(t, s, "check_page",
		map[string]any{"pages": []string{key}}))
	assert.Contains(t, checked["changed"], key)
}
