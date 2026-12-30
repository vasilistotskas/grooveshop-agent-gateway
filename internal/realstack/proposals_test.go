//go:build realstack

package realstack

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
)

const (
	blogWriteScope = "admin:blog:write"
	updatePost     = "update_published_post"
	editorEmail    = "blog-admin@realstack.test"
)

// Read the post and the app's changes independently of the tool answers.
// The staff identity lives in public, the post and proposals in the store.
const blogSetup = `
import json
from django_tenants.utils import tenant_context
from agent.actions import proposals
from agent.models import AgentChange
from blog.models.post import BlogPost
from tenant.auth_backends import PlatformStaffBackend
from tenant.models import Tenant
from user.models import UserAccount

store = Tenant.objects.get(schema_name="demostore")
editor = PlatformStaffBackend().get_user(UserAccount.objects.get(email=%q).pk)
`

type blogSnapshot struct {
	Post    int
	Title   string
	Count   int
	Waiting string
	Expiry  time.Time
}

func readBlog(t *testing.T, post int) blogSnapshot {
	t.Helper()
	line := managePy(t, fmt.Sprintf(blogSetup+`
with tenant_context(store):
    posts = BlogPost.objects.filter(is_published=True)
    pk = %d
    post = posts.get(pk=pk) if pk else posts.order_by("pk").first()
    changes = AgentChange.objects.filter(staff_id=editor.pk, action=%q)
    waiting = changes.filter(state="proposed").first()
    print("REALSTACK", json.dumps({
        "post": post.pk,
        "title": post.safe_translation_getter("title", language_code="el"),
        "count": changes.count(),
        "waiting": str(waiting.pk) if waiting else "",
        "expiry": waiting.expires_at.isoformat() if waiting else None,
    }))
`, editorEmail, post, updatePost))
	var snapshot blogSnapshot
	require.NoError(t, json.Unmarshal([]byte(line), &snapshot))
	return snapshot
}

func (b blogSnapshot) adminURL() string {
	return "https://" + apiHost + "/admin/agent/agentchange/" + b.Waiting + "/change/"
}

func (b blogSnapshot) checkStatus(t *testing.T, s *mcp.ClientSession, state string) {
	t.Helper()
	out := structured(t, call(t, s, "proposal_status", map[string]any{"change": b.Waiting}))
	assert.Equal(t, updatePost, out["action"])
	assert.Equal(t, b.Waiting, out["change"])
	assert.Equal(t, state, out["state"])
}

func TestAnAppProposesAChangeToAPublishedPost(t *testing.T) {
	s, token := adminSession(t, editorEmail, []string{blogWriteScope})
	var hints *mcp.ToolAnnotations
	for tool, err := range s.Tools(t.Context(), nil) {
		require.NoError(t, err)
		if tool.Name == updatePost {
			hints = tool.Annotations
		}
	}
	require.NotNil(t, hints, updatePost)
	assert.False(t, hints.ReadOnlyHint)
	assert.Equal(t, new(true), hints.DestructiveHint)
	assert.False(t, hints.IdempotentHint)
	assert.Equal(t, new(false), hints.OpenWorldHint)

	before := readBlog(t, 0)
	require.NotEmpty(t, before.Title)
	require.Zero(t, before.Count)
	retitle := func(title string) map[string]any {
		return map[string]any{
			"post":         before.Post,
			"translations": map[string]any{"el": map[string]string{"title": title}},
		}
	}

	const approved = "Ο νέος τίτλος"
	require.NotEqual(t, approved, before.Title)
	for i, step := range []struct {
		title, decision, state, wantTitle string
	}{
		{approved, "apply", "applied", approved},
		{"Άλλος τίτλος", "decline", "declined", approved},
	} {
		out := structured(t, call(t, s, updatePost, retitle(step.title)))
		p := readBlog(t, before.Post)
		require.Equal(t, before.Title, p.Title)
		require.Equal(t, i+1, p.Count)
		require.NotEmpty(t, p.Waiting)
		assert.Equal(t, updatePost, out["action"])
		assert.Equal(t, "proposed", out["state"])
		assert.Equal(t, p.Waiting, out["change"])
		assert.Equal(t, p.adminURL(), out["adminUrl"])
		expiry, _ := out["expiresAt"].(string)
		until, err := time.Parse(time.RFC3339, expiry)
		require.NoError(t, err)
		assert.True(t, until.Equal(p.Expiry), "expiry %s, stored %s", until, p.Expiry)
		p.checkStatus(t, s, "proposed")

		// The admin page calls these services as the signed-in person.
		managePy(t, fmt.Sprintf(blogSetup+`
with tenant_context(store):
    proposals.%s(%q, editor)
`, editorEmail, step.decision, p.Waiting))
		p.checkStatus(t, s, step.state)
		before = readBlog(t, before.Post)
		require.Equal(t, step.wantTitle, before.Title)
		require.Empty(t, before.Waiting)
	}

	// The SDK sends accept and the server's request state back in a
	// second tools/call. Opening the link leaves just one more proposal.
	var request atomic.Pointer[mcp.ElicitParams]
	links := connectAdminWith(t, token, &mcp.ClientOptions{
		Capabilities: &mcp.ClientCapabilities{
			Elicitation: &mcp.ElicitationCapabilities{
				URL: &mcp.URLElicitationCapabilities{},
			},
		},
		ElicitationHandler: func(
			_ context.Context, req *mcp.ElicitRequest,
		) (*mcp.ElicitResult, error) {
			if !request.CompareAndSwap(nil, req.Params) {
				t.Error("asked to open the link more than once")
				return &mcp.ElicitResult{Action: "cancel"}, nil
			}
			return &mcp.ElicitResult{Action: "accept"}, nil
		},
	})
	res := call(t, links, updatePost, retitle("Τίτλος σε αναμονή"))
	var refusal mcptool.ToolError
	require.NoError(t, json.Unmarshal([]byte(errorText(t, res)), &refusal))
	assert.Equal(t, "awaiting_approval", refusal.Code)
	after := readBlog(t, before.Post)
	require.Equal(t, before.Count+1, after.Count)
	require.NotEmpty(t, after.Waiting)
	assert.Equal(t, approved, after.Title)
	after.checkStatus(t, links, "proposed")
	link := request.Load()
	require.NotNil(t, link)
	assert.Equal(t, "url", link.Mode)
	assert.Equal(t, after.adminURL(), link.URL)
}
