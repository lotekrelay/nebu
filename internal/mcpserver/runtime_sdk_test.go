package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/internal/custom"
	"github.com/lotekrelay/nebu/pkg/events"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Keeps the embedded MCP reference and docs/design/runtime-sdk.md byte-for-byte identical.
func TestRuntimeSDKDocMatchesDesignDoc(t *testing.T) {
	designPath := filepath.Join("..", "..", "docs", "design", "runtime-sdk.md")
	disk, err := os.ReadFile(designPath)
	if err != nil {
		t.Fatalf("read %s: %v", designPath, err)
	}
	if string(disk) != runtimeSDKDoc {
		t.Fatalf("internal/mcpserver/runtime_sdk.md has drifted from %s — keep them identical", designPath)
	}
}

// Verifies the complete YAML example embedded in the Runtime SDK reference actually parses,
// validates, and renders cleanly through Nebu's custom runtime engine.
func TestRuntimeSDKExampleYAMLValidates(t *testing.T) {
	const fence = "```yaml\n"
	start := strings.Index(runtimeSDKDoc, fence)
	if start < 0 {
		t.Fatal("missing ```yaml example block in runtime_sdk.md")
	}
	rest := runtimeSDKDoc[start+len(fence):]
	end := strings.Index(rest, "\n```")
	if end < 0 {
		t.Fatal("unterminated ```yaml example block in runtime_sdk.md")
	}
	yamlBlock := rest[:end]

	spec, err := custom.ParseYAML([]byte(yamlBlock))
	if err != nil {
		t.Fatalf("ParseYAML(example): %v", err)
	}
	rt, err := runtimes.NewCustomSpecRuntime(spec, "/tmp/bundle")
	if err != nil {
		t.Fatalf("NewCustomSpecRuntime(example): %v", err)
	}
	cmd, err := rt.Launch(runtimes.Launch{
		Name:       "minicpmo",
		InstanceID: "inst-1",
		SlotID:     "slot-1",
		Host:       "127.0.0.1",
		Port:       43380,
		Ports:      map[string]int{"http": 43380},
		BundleDir:  "/tmp/bundle",
		StateDir:   "/tmp/state",
		CacheDir:   "/tmp/cache",
		TmpDir:     "/tmp/tmp",
		Model: &v1.StoredModel{
			SourceId: "huggingface",
			Repo:     "openbmb/MiniCPM-o-5_5",
			Group:    "default",
			FormatId: "raw",
			Path:     "/tmp/model",
		},
		Artifacts: map[string]string{
			"weights":     "/tmp/model",
			"weights_dir": "/tmp/model",
		},
	})
	if err != nil {
		t.Fatalf("Launch(example): %v", err)
	}
	if cmd.Env["NEBU_RUNTIME_ID"] != "minicpmo" {
		t.Fatalf("NEBU_RUNTIME_ID = %q, want minicpmo", cmd.Env["NEBU_RUNTIME_ID"])
	}
	if cmd.Env["NEBU_ROUTE_NAME"] != "minicpmo" {
		t.Fatalf("NEBU_ROUTE_NAME = %q, want minicpmo", cmd.Env["NEBU_ROUTE_NAME"])
	}
}

// Verifies Morpheus / MCP clients can read the Runtime SDK reference via both the read-only
// get_runtime_sdk_reference tool (full and per-topic) and the nebu://runtime-sdk MCP resource.
func TestRuntimeSDKMCPToolAndResource(t *testing.T) {
	ctx := context.Background()
	reg, err := runtimes.New(runtimes.All())
	if err != nil {
		t.Fatal(err)
	}
	bus := events.New()
	cm := &custom.Manager{
		Dir:      t.TempDir(),
		StateDir: t.TempDir(),
		Runtimes: reg,
		Events:   bus,
	}
	if err := cm.Load(ctx); err != nil {
		t.Fatal(err)
	}

	srv := New(Deps{
		Runtimes: reg,
		Custom:   cm,
		Events:   bus,
	})
	ct, st := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-morpheus", Version: "1.0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	// Ensure get_runtime_sdk_reference is advertised as read-only (auto-approved for Morpheus).
	toolsRes, err := cs.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, tl := range toolsRes.Tools {
		if tl.Name == "get_runtime_sdk_reference" {
			found = true
			if tl.Annotations == nil || !tl.Annotations.ReadOnlyHint {
				t.Fatalf("get_runtime_sdk_reference must set ReadOnlyHint=true, got %+v", tl.Annotations)
			}
		}
	}
	if !found {
		t.Fatal("get_runtime_sdk_reference tool not registered")
	}

	// Verify instructions direct agents to get_runtime_sdk_reference.
	if init := cs.InitializeResult(); init == nil || !strings.Contains(init.Instructions, "get_runtime_sdk_reference") {
		t.Fatal("MCP initialize instructions must direct clients to get_runtime_sdk_reference")
	}

	// Query every topic and verify exact wire-contract anchors.
	checks := map[string]string{
		"":         "CustomRuntimeSpec",
		"all":      "NebuSDK",
		"yaml":     "CustomSpeech",
		"launch":   "NEBU_RUNTIME_ID",
		"bridge":   "/voices/{name_or_id}/sample",
		"realtime": "ref_audio_media_type",
		"proxy":    "X-Forwarded-Prefix",
		"python":   "def voice_sample",
	}
	for topic, want := range checks {
		args := map[string]any{}
		if topic != "" {
			args["topic"] = topic
		}
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_runtime_sdk_reference", Arguments: args})
		if err != nil {
			t.Fatalf("get_runtime_sdk_reference(%q): %v", topic, err)
		}
		if res.IsError || len(res.Content) == 0 {
			t.Fatalf("get_runtime_sdk_reference(%q) failed: %+v", topic, res)
		}
		txt := res.Content[0].(*mcp.TextContent).Text
		if !strings.Contains(txt, want) {
			t.Fatalf("topic %q missing %q", topic, want)
		}
	}

	// Unknown topic returns a tool error listing valid topics.
	badRes, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "get_runtime_sdk_reference",
		Arguments: map[string]any{"topic": "nonexistent"},
	})
	if err == nil && (badRes == nil || !badRes.IsError) {
		t.Fatalf("expected error for unknown topic, got %+v", badRes)
	}

	// Verify nebu://runtime-sdk MCP resource matches embedded doc.
	rr, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "nebu://runtime-sdk"})
	if err != nil {
		t.Fatalf("ReadResource(nebu://runtime-sdk): %v", err)
	}
	if len(rr.Contents) != 1 || rr.Contents[0].Text != runtimeSDKDoc {
		t.Fatalf("nebu://runtime-sdk resource content mismatch")
	}
}
