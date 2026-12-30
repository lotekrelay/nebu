package daemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"

	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/mcpserver"
	"github.com/lotekrelay/nebu/internal/slots"
	"github.com/lotekrelay/nebu/internal/tools"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// daemonRuntimeControl adapts daemon managers to gateway.RuntimeControl for /_runtime/self/* and /_runtime/control/*.
type daemonRuntimeControl struct {
	d *Daemon
}

func newDaemonRuntimeControl(d *Daemon) *daemonRuntimeControl {
	return &daemonRuntimeControl{d: d}
}

func (c *daemonRuntimeControl) InstanceSecrets(instanceID string) map[string]string {
	if c.d.Instances == nil {
		return nil
	}
	return c.d.Instances.InstanceSecrets(instanceID)
}

func (c *daemonRuntimeControl) PatchInventory(ctx context.Context, instanceID string, rawJSON []byte) (any, error) {
	if c.d.Instances == nil {
		return nil, errors.New("instances manager unavailable")
	}
	var patch instances.InventoryPatch
	if err := json.Unmarshal(rawJSON, &patch); err != nil {
		return nil, fmt.Errorf("invalid inventory patch: %w", err)
	}
	inv, err := c.d.Instances.PatchInventory(ctx, instanceID, patch)
	if err != nil {
		return nil, err
	}
	return protoToRawJSON(inv), nil
}

func (c *daemonRuntimeControl) UpdateSelfStatus(instanceID, phase string, progress float64, message string) error {
	if c.d.Instances == nil {
		return errors.New("instances manager unavailable")
	}
	return c.d.Instances.UpdateSelfStatus(instanceID, phase, progress, message)
}

func (c *daemonRuntimeControl) UpdateSelfMetrics(instanceID string, metrics map[string]float64) error {
	if c.d.Instances == nil {
		return errors.New("instances manager unavailable")
	}
	return c.d.Instances.UpdateSelfMetrics(instanceID, metrics)
}

func (c *daemonRuntimeControl) HostProfile(ctx context.Context) (any, error) {
	if c.d.Host == nil {
		return nil, errors.New("host prober unavailable")
	}
	prof, err := c.d.Host.Profile(ctx, false)
	if err != nil {
		return nil, err
	}
	return protoToRawJSON(prof), nil
}

func (c *daemonRuntimeControl) ListRoutes(_ context.Context) (any, error) {
	if c.d.Pools == nil {
		return []any{}, nil
	}
	routes := c.d.Pools.Routes()
	out := make([]json.RawMessage, 0, len(routes))
	for _, r := range routes {
		out = append(out, protoToRawJSON(r))
	}
	return out, nil
}

func (c *daemonRuntimeControl) ListSlots(_ context.Context) (any, error) {
	if c.d.Slots == nil {
		return []any{}, nil
	}
	list := c.d.Slots.List()
	out := make([]json.RawMessage, 0, len(list))
	for _, s := range list {
		out = append(out, protoToRawJSON(slots.Sanitize(s)))
	}
	return out, nil
}

func (c *daemonRuntimeControl) ListInstances(_ context.Context) (any, error) {
	if c.d.Instances == nil {
		return []any{}, nil
	}
	list := c.d.Instances.List(false)
	out := make([]json.RawMessage, 0, len(list))
	for _, in := range list {
		out = append(out, protoToRawJSON(instances.Sanitize(in)))
	}
	return out, nil
}

func (c *daemonRuntimeControl) ListModels(_ context.Context) (any, error) {
	if c.d.Store == nil {
		return []any{}, nil
	}
	list, err := c.d.Store.ListManifests()
	if err != nil {
		return nil, err
	}
	out := make([]json.RawMessage, 0, len(list))
	for _, m := range list {
		out = append(out, protoToRawJSON(m))
	}
	return out, nil
}

func (c *daemonRuntimeControl) ListVoices(ctx context.Context) (any, error) {
	if c.d.DB == nil {
		return []any{}, nil
	}
	rows, err := c.d.DB.ListAllVoices(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, voiceControlJSON(row.Voice, row.Digest != ""))
	}
	return out, nil
}

func (c *daemonRuntimeControl) GetVoice(ctx context.Context, nameOrID string) (any, []byte, string, error) {
	if c.d.DB == nil {
		return nil, nil, "", errors.New("voices unavailable")
	}
	row, err := c.d.DB.FindAnyVoice(ctx, nameOrID)
	if err != nil {
		return nil, nil, "", err
	}
	var clip []byte
	if row.Digest != "" && c.d.Store != nil {
		if data, rerr := os.ReadFile(c.d.Store.BlobPath(row.Digest)); rerr == nil {
			clip = data
		}
	}
	return voiceControlJSON(row.Voice, len(clip) > 0), clip, "audio/wav", nil
}

func voiceControlJSON(v *v1.Voice, hasSample bool) map[string]any {
	return map[string]any{
		"id":           v.GetId(),
		"name":         v.GetName(),
		"kind":         v.GetKind().String(),
		"shared":       v.GetShared(),
		"description":  v.GetDescription(),
		"model":        v.GetModel(),
		"preset":       v.GetPreset(),
		"language":     v.GetLanguage(),
		"instructions": v.GetInstructions(),
		"transcript":   v.GetTranscript(),
		"speed":        v.GetSpeed(),
		"params":       v.GetParams(),
		"has_sample":   hasSample,
		"sample_path":  "/_runtime/control/voices/" + v.GetName() + "/sample",
	}
}

func protoToRawJSON(m proto.Message) json.RawMessage {
	if m == nil {
		return json.RawMessage("null")
	}
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
	if err != nil {
		return json.RawMessage("null")
	}
	return raw
}

// daemonNebuTools bridges Nebu's own in-process *mcp.Server to /_runtime/tools for inject.nebu_tools.
type daemonNebuTools struct {
	ctx    context.Context
	server *mcp.Server
	log    *slog.Logger

	mu      sync.Mutex
	session *mcp.ClientSession
	closeFn func() error
}

func newDaemonNebuTools(ctx context.Context, server *mcp.Server, log *slog.Logger) *daemonNebuTools {
	return &daemonNebuTools{ctx: ctx, server: server, log: log}
}

func (n *daemonNebuTools) ensureSession() (*mcp.ClientSession, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.session != nil {
		return n.session, nil
	}
	if n.server == nil {
		return nil, errors.New("mcp server unavailable")
	}
	id := auth.Identity{
		Provider: "daemon",
		Subject:  "runtime-bridge",
		Role:     v1.Role_ROLE_ADMIN,
		Scopes:   auth.RoleScopes(v1.Role_ROLE_ADMIN),
	}
	cs, closeFn, err := mcpserver.ConnectInMemory(n.ctx, n.server, id)
	if err != nil {
		return nil, err
	}
	n.session = cs
	n.closeFn = closeFn
	return cs, nil
}

func (n *daemonNebuTools) Close() {
	n.mu.Lock()
	fn := n.closeFn
	n.session = nil
	n.closeFn = nil
	n.mu.Unlock()
	if fn != nil {
		_ = fn()
	}
}

func (n *daemonNebuTools) List(ctx context.Context) ([]tools.Tool, error) {
	cs, err := n.ensureSession()
	if err != nil {
		return nil, err
	}
	var out []tools.Tool
	var cursor string
	for {
		res, err := cs.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, err
		}
		for _, t := range res.Tools {
			schema := json.RawMessage(`{"type":"object","properties":{}}`)
			if t.InputSchema != nil {
				if raw, merr := json.Marshal(t.InputSchema); merr == nil && len(raw) > 0 && string(raw) != "null" {
					schema = raw
				}
			}
			ro := t.Annotations != nil && t.Annotations.ReadOnlyHint
			out = append(out, tools.Tool{
				Name:        t.Name,
				Description: t.Description,
				Schema:      schema,
				ReadOnly:    ro,
				Inner:       t.Name,
			})
		}
		if res.NextCursor == "" {
			break
		}
		cursor = res.NextCursor
	}
	return out, nil
}

func (n *daemonNebuTools) Call(ctx context.Context, name string, args json.RawMessage) (*tools.Result, error) {
	cs, err := n.ensureSession()
	if err != nil {
		return nil, err
	}
	var argsObj any = map[string]any{}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &argsObj); err != nil {
			return &tools.Result{Failed: true, Parts: []tools.Part{{Type: "text", Text: "invalid arguments: " + err.Error()}}}, nil
		}
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: argsObj})
	if err != nil {
		return &tools.Result{Failed: true, Parts: []tools.Part{{Type: "text", Text: err.Error()}}}, err
	}
	out := &tools.Result{Failed: res.IsError, Asked: true}
	for _, c := range res.Content {
		switch item := c.(type) {
		case *mcp.TextContent:
			out.Parts = append(out.Parts, tools.Part{Type: "text", Text: item.Text})
		case *mcp.ImageContent:
			out.Parts = append(out.Parts, tools.Part{Type: "image", MediaType: item.MIMEType, Data: base64.StdEncoding.EncodeToString(item.Data)})
		case *mcp.AudioContent:
			out.Parts = append(out.Parts, tools.Part{Type: "audio", MediaType: item.MIMEType, Data: base64.StdEncoding.EncodeToString(item.Data)})
		case *mcp.EmbeddedResource:
			if item.Resource != nil {
				out.Parts = append(out.Parts, tools.Part{
					Type:      "resource",
					URI:       item.Resource.URI,
					MediaType: item.Resource.MIMEType,
					Text:      item.Resource.Text,
					Data:      base64.StdEncoding.EncodeToString(item.Resource.Blob),
				})
			}
		}
	}
	return out, nil
}
