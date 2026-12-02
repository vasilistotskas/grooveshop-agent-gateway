package chat

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/openai/openai-go/v3"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/django"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcpsrv"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/modelloop"
)

// bridge is a turn's in-process MCP client over the shared tool server
// (modelloop.Bridge), with what the chat makes of the tools' results:
// the cart they named and the products they returned.
//
// A bridge is one turn's and is used from that turn's goroutine only:
// its tool calls run one after another, and its state is read when the
// turn ends, finished or failed. The server's tool handlers reach only
// activity, which is atomic: a handler whose call the turn gave up on
// (the shopper left, the pod is stopping) can still be running then, and
// what it records after that is read by nobody.
type bridge struct {
	mcp *modelloop.Bridge

	cartID   string
	activity *mcpsrv.CartActivity
	// productsSent dedupes product cards across the turn's tool calls.
	productsSent map[int64]bool
}

// bridgeClient is the name the bridge's MCP client connects under.
const bridgeClient = "grooveshop-chat"

// newBridge connects an MCP client to the shared server over in-memory
// transports. ctx must carry the tenant — it becomes the server session's
// base context, exactly like the HTTP transport path.
func newBridge(
	ctx context.Context, server *mcp.Server, rec mcptool.Recorder,
) (*bridge, error) {
	serverT, clientT := mcp.NewInMemoryTransports()
	return connectBridge(ctx, server, rec, serverT, clientT)
}

// connectBridge connects server over serverT and the bridge's client over
// clientT, with the turn's cart activity on the session's context.
func connectBridge(
	ctx context.Context, server *mcp.Server, rec mcptool.Recorder,
	serverT, clientT mcp.Transport,
) (*bridge, error) {
	activity := &mcpsrv.CartActivity{}
	ctx = mcpsrv.WithCartActivity(ctx, activity)
	br, err := modelloop.ConnectOver(ctx, server, bridgeClient, rec,
		serverT, clientT)
	if err != nil {
		return nil, err
	}
	return &bridge{mcp: br, activity: activity}, nil
}

func (b *bridge) close() {
	b.mcp.Close()
}

// tools converts every MCP tool the store is served into an
// OpenAI-protocol function tool. The shared server carries the chat's
// tools for every feature (the account and UCP tools are /mcp's alone,
// mcpsrv.NewChatServer), so a tool whose feature the store switched off
// is left out here (mcpsrv.Offered), and only an offered tool is
// callable.
func (b *bridge) tools(
	ctx context.Context, features django.StoreFeatures,
) ([]openai.ChatCompletionToolUnionParam, error) {
	return b.mcp.Tools(ctx, func(name string) bool {
		return mcpsrv.Offered(name, features)
	})
}

// call executes one tool (modelloop.Bridge.Call) and answers the text the
// model is told, plus the products event for the widget when the result
// names products; failed reports whether the call failed, for the
// widget's step state. Only a dead request context is an error.
func (b *bridge) call(
	ctx context.Context, name string, input map[string]any,
) (text string, products *productsEvent, failed bool, err error) {
	res, err := b.mcp.Call(ctx, name, input)
	if err != nil {
		return "", nil, true, err
	}
	if !res.Failed && res.Structured != nil {
		b.recordCartState(name, res.Structured)
		products = b.recordProducts(name, input, res.Structured)
	}
	return res.Text, products, res.Failed, nil
}

// recordCartState tracks the active cart id, so the widget can adopt it:
// a tool that changes the cart names it in its result. Whether the turn
// changed the cart the tools record themselves (mcpsrv.CartActivity).
func (b *bridge) recordCartState(tool string, structured []byte) {
	if !mcpsrv.ChangesCart(tool) {
		return
	}
	var payload struct {
		CartID string `json:"cartId"`
	}
	if err := json.Unmarshal(structured, &payload); err == nil &&
		payload.CartID != "" {
		b.cartID = payload.CartID
	}
}

func (b *bridge) cartState() (cartID string, mutated bool) {
	return b.cartID, b.activity.Mutated()
}
