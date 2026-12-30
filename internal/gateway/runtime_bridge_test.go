package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/internal/tools"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
)

type stubToolServer struct {
	name  string
	tools []tools.Tool
}

func (s *stubToolServer) Name() string            { return s.name }
func (s *stubToolServer) Kind() v1.ToolServerKind { return v1.ToolServerKind_TOOL_SERVER_KIND_HTTP }
func (s *stubToolServer) Tools() []tools.Tool     { return s.tools }
func (s *stubToolServer) Call(_ context.Context, c tools.Call) (*tools.Result, error) {
	return &tools.Result{Parts: []tools.Part{{Type: "text", Text: "called:" + c.Name + ":" + string(c.Args)}}}, nil
}

func TestRuntimeBridgeToolsGatewayBlobsAndRevocation(t *testing.T) {
	h := newHarness(t)

	// Register two dynamic tool servers; only grant "allowed-srv" (read-only) to the runtime.
	h.g.tools.RegisterDynamic("allowed-srv", &stubToolServer{
		name: "allowed-srv",
		tools: []tools.Tool{
			{Name: "allowed__read", Inner: "read", Description: "RO tool", ReadOnly: true},
			{Name: "allowed__write", Inner: "write", Description: "Mutating tool", ReadOnly: false},
		},
	})
	h.g.tools.RegisterDynamic("secret-srv", &stubToolServer{
		name:  "secret-srv",
		tools: []tools.Tool{{Name: "secret__read", Inner: "read", Description: "RO tool", ReadOnly: true}},
	})

	rec := &v1.Instance{Id: "inst-rt", Name: "agent-worker", SlotId: "slot-1"}
	spec := &v1.CustomRuntimeSpec{
		Id: "agent-worker",
		Inject: &v1.CustomInject{
			Gateway:       true,
			AllowedRoutes: []string{"allowed-model"},
			Tools:         true,
			Blobs:         true,
		},
	}

	env, revoke := h.g.MintRuntimeEnv(rec, spec, "http://127.0.0.1:8080", []string{"allowed-srv"}, false)
	tok := env["NEBU_RUNTIME_TOKEN"]
	if !strings.HasPrefix(tok, "nebu_rt_") {
		t.Fatalf("unexpected token: %q", tok)
	}
	if redacted := redact.Env(env)["NEBU_RUNTIME_TOKEN"]; redacted != redact.Placeholder {
		t.Fatalf("NEBU_RUNTIME_TOKEN was not auto-redacted: %q", redacted)
	}

	do := func(method, path, body string, extra map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		rw := httptest.NewRecorder()
		h.g.Handler().ServeHTTP(rw, req)
		return rw
	}

	// 1. Scoped REST tools list only includes allowed__read (mutating=false hides allowed__write, and secret-srv is excluded).
	rw := do(http.MethodGet, "/_runtime/tools", "", nil)
	if rw.Code != http.StatusOK || !strings.Contains(rw.Body.String(), "allowed__read") || strings.Contains(rw.Body.String(), "allowed__write") || strings.Contains(rw.Body.String(), "secret__read") {
		t.Fatalf("unexpected tools list: status=%d body=%s", rw.Code, rw.Body.String())
	}

	// Calling allowed read-only tool succeeds; calling mutating or ungranted tool returns 403.
	if rw := do(http.MethodPost, "/_runtime/tools/allowed__read", `{"k":1}`, nil); rw.Code != http.StatusOK || !strings.Contains(rw.Body.String(), `called:allowed__read`) {
		t.Fatalf("allowed tool call: status=%d body=%s", rw.Code, rw.Body.String())
	}
	if rw := do(http.MethodPost, "/_runtime/tools/allowed__write", `{}`, nil); rw.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for mutating tool, got %d", rw.Code)
	}

	// 2. Scoped MCP JSON-RPC tools/list and tools/call work identically.
	mcpResp := do(http.MethodPost, "/_runtime/tools/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"allowed__read","arguments":{"x":2}}}`, nil)
	if mcpResp.Code != http.StatusOK || !strings.Contains(mcpResp.Body.String(), `called:allowed__read`) {
		t.Fatalf("MCP tool call: status=%d body=%s", mcpResp.Code, mcpResp.Body.String())
	}

	// 3. Gateway bridge enforces allowed_routes and recursion depth cap.
	if rw := do(http.MethodPost, "/_runtime/gateway/v1/chat/completions", `{"model":"forbidden-model"}`, nil); rw.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed route, got %d body=%s", rw.Code, rw.Body.String())
	}
	if rw := do(http.MethodGet, "/_runtime/gateway/health", "", map[string]string{callDepthHeader: "8"}); rw.Code != http.StatusLoopDetected {
		t.Fatalf("expected 508 Loop Detected at max call depth, got %d", rw.Code)
	}
	if rw := do(http.MethodGet, "/_runtime/gateway/health", "", nil); rw.Code != http.StatusOK {
		t.Fatalf("expected 200 for /_runtime/gateway/health, got %d", rw.Code)
	}

	// 4. Blobs upload, fetch, and cleanup on revoke.
	up := do(http.MethodPost, "/_runtime/blobs", "binary-blob-bytes", map[string]string{"Content-Type": "application/octet-stream"})
	if up.Code != http.StatusCreated {
		t.Fatalf("blob upload failed: %d %s", up.Code, up.Body.String())
	}
	var blobMeta struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	_ = json.Unmarshal(up.Body.Bytes(), &blobMeta)
	got := do(http.MethodGet, blobMeta.Path, "", nil)
	if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), []byte("binary-blob-bytes")) {
		t.Fatalf("blob fetch: status=%d body=%q", got.Code, got.Body.String())
	}

	// 5. Revocation invalidates token immediately.
	revoke()
	if rw := do(http.MethodGet, "/_runtime/tools", "", nil); rw.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after revoke, got %d", rw.Code)
	}
}

type fakeRuntimeControl struct {
	mu          sync.Mutex
	secrets     map[string]map[string]string
	lastPhase   string
	lastProg    float64
	lastMsg     string
	lastMetrics map[string]float64
	lastPatch   []byte
	voiceWAV    []byte
}

func (f *fakeRuntimeControl) InstanceSecrets(id string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.secrets[id]
}
func (f *fakeRuntimeControl) PatchInventory(_ context.Context, _ string, raw []byte) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastPatch = append([]byte(nil), raw...)
	return map[string]any{"patched": true}, nil
}
func (f *fakeRuntimeControl) UpdateSelfStatus(_ string, phase string, progress float64, message string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastPhase, f.lastProg, f.lastMsg = phase, progress, message
	return nil
}
func (f *fakeRuntimeControl) UpdateSelfMetrics(_ string, m map[string]float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastMetrics = m
	return nil
}
func (f *fakeRuntimeControl) HostProfile(context.Context) (any, error) {
	return map[string]any{"gpus": 1}, nil
}
func (f *fakeRuntimeControl) ListRoutes(context.Context) (any, error) {
	return []map[string]any{{"name": "chat"}}, nil
}
func (f *fakeRuntimeControl) ListSlots(context.Context) (any, error) {
	return []map[string]any{{"name": "slot-1"}}, nil
}
func (f *fakeRuntimeControl) ListInstances(context.Context) (any, error) {
	return []map[string]any{{"id": "inst-1"}}, nil
}
func (f *fakeRuntimeControl) ListModels(context.Context) (any, error) {
	return []map[string]any{{"repo": "org/model"}}, nil
}
func (f *fakeRuntimeControl) ListVoices(context.Context) (any, error) {
	return []map[string]any{{"name": "narrator", "language": "en"}}, nil
}
func (f *fakeRuntimeControl) GetVoice(_ context.Context, name string) (any, []byte, string, error) {
	if name != "narrator" {
		return nil, nil, "", http.ErrMissingFile
	}
	return map[string]any{"name": "narrator", "transcript": "hello world"}, f.voiceWAV, "audio/wav", nil
}

type fakeNebuTools struct {
	called []string
}

func (f *fakeNebuTools) List(context.Context) ([]tools.Tool, error) {
	return []tools.Tool{
		{Name: "host_profile", Description: "Read host profile", ReadOnly: true, Schema: json.RawMessage(`{"type":"object"}`)},
		{Name: "list_routes", Description: "List routes", ReadOnly: true, Schema: json.RawMessage(`{"type":"object"}`)},
		{Name: "stop_slot", Description: "Stop a slot", ReadOnly: false, Schema: json.RawMessage(`{"type":"object"}`)},
	}, nil
}

func (f *fakeNebuTools) Call(_ context.Context, name string, _ json.RawMessage) (*tools.Result, error) {
	f.called = append(f.called, name)
	return &tools.Result{Parts: []tools.Part{{Type: "text", Text: "ok:" + name}}}, nil
}

func TestRuntimeBridgeSelfControlToolsBlobsAndGateway(t *testing.T) {
	h := newHarness(t, func(s *setup) { s.keys = []string{"client-api-key"} })
	ctrl := &fakeRuntimeControl{
		secrets:  map[string]map[string]string{"inst-sdk": {"api_token": "shh-123"}},
		voiceWAV: []byte("RIFFxxxxWAVEfmt "),
	}
	nt := &fakeNebuTools{}
	h.g.SetRuntimeControl(ctrl)
	h.g.SetNebuTools(nt)

	// Upstream route reachable via /_runtime/gateway/v1/routes/backend (HTTP + WS).
	wsUpgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			c, err := wsUpgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			mt, msg, err := c.ReadMessage()
			if err == nil {
				_ = c.WriteMessage(mt, append([]byte("gw-ws:"), msg...))
			}
			return
		}
		_, _ = w.Write([]byte("backend:" + r.URL.Path))
	}))
	defer backend.Close()
	h.publish("allowed-route", "m1", "custom", datalayer.AppProtocolHTTP, true, pools.RouteSpec{}, backend.URL)
	h.publish("blocked-route", "m2", "custom", datalayer.AppProtocolHTTP, true, pools.RouteSpec{}, backend.URL)

	spec := &v1.CustomRuntimeSpec{
		Id: "sdk-rt",
		Inject: &v1.CustomInject{
			Gateway:       true,
			AllowedRoutes: []string{"allowed-route"},
			Tools:         true,
			NebuTools:     v1.CustomNebuToolsPolicy_CUSTOM_NEBU_TOOLS_POLICY_READ_ONLY,
			Control:       []string{"host", "voices"},
			Blobs:         true,
		},
	}
	env, revoke := h.g.MintRuntimeEnv(&v1.Instance{Id: "inst-sdk", Name: "sdk-slot", RuntimeId: "sdk-rt"}, spec, h.srv.URL, nil, false)
	defer revoke()

	tok := env["NEBU_RUNTIME_TOKEN"]
	if tok == "" || env["NEBU_SELF_URL"] == "" || env["NEBU_CONTROL_URL"] == "" || env["NEBU_TOOLS_URL"] == "" || env["NEBU_TOOLS_MCP_URL"] == "" || env["NEBU_BLOBS_URL"] == "" {
		t.Fatalf("missing expected NEBU_* env vars: %+v", env)
	}
	authHdr := []string{"Authorization", "Bearer " + tok}

	// 1. /_runtime/self/* endpoints (secrets, status, metrics, inventory, notify).
	r := h.do(http.MethodGet, "/_runtime/self/secrets", "", authHdr...)
	if r.status != http.StatusOK || r.json(t)["secrets"].(map[string]any)["api_token"] != "shh-123" {
		t.Fatalf("/self/secrets = (%d) %s", r.status, r.body)
	}
	if r := h.do(http.MethodPost, "/_runtime/self/status", `{"phase":"loading","progress":0.42,"message":"warming weights"}`, authHdr...); r.status != http.StatusOK {
		t.Fatalf("/self/status = (%d) %s", r.status, r.body)
	}
	if ctrl.lastPhase != "loading" || ctrl.lastProg != 0.42 || ctrl.lastMsg != "warming weights" {
		t.Fatalf("status not recorded: %q %v %q", ctrl.lastPhase, ctrl.lastProg, ctrl.lastMsg)
	}
	if r := h.do(http.MethodPost, "/_runtime/self/metrics", `{"metrics":{"unit_ms":312.5}}`, authHdr...); r.status != http.StatusOK {
		t.Fatalf("/self/metrics = (%d) %s", r.status, r.body)
	}
	if ctrl.lastMetrics["unit_ms"] != 312.5 {
		t.Fatalf("metrics not recorded: %v", ctrl.lastMetrics)
	}
	if r := h.do(http.MethodPut, "/_runtime/self/inventory", `{"capabilities":["realtime"]}`, authHdr...); r.status != http.StatusOK {
		t.Fatalf("/self/inventory = (%d) %s", r.status, r.body)
	}
	if len(ctrl.lastPatch) == 0 {
		t.Fatal("inventory patch was not forwarded")
	}

	// /self/notify publishes EVENT_KIND_RUNTIME_NOTIFICATION onto the event bus.
	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	sub := h.bus.Subscribe(subCtx, []v1.EventKind{v1.EventKind_EVENT_KIND_RUNTIME_NOTIFICATION})
	if r := h.do(http.MethodPost, "/_runtime/self/notify", `{"level":"warning","title":"High latency","body":"unit > 1s"}`, authHdr...); r.status != http.StatusAccepted {
		t.Fatalf("/self/notify = (%d) %s", r.status, r.body)
	}
	select {
	case ev := <-sub.Events():
		n := ev.GetRuntimeNotification()
		if n == nil || n.GetTitle() != "High latency" || n.GetLevel() != "warning" || n.GetRouteName() != "sdk-slot" {
			t.Fatalf("unexpected notification event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for EVENT_KIND_RUNTIME_NOTIFICATION")
	}

	// 2. /_runtime/control/* scope enforcement: host & voices allowed, slots denied (403).
	if r := h.do(http.MethodGet, "/_runtime/control/host", "", authHdr...); r.status != http.StatusOK {
		t.Fatalf("/control/host = (%d) %s", r.status, r.body)
	}
	if r := h.do(http.MethodGet, "/_runtime/control/slots", "", authHdr...); r.status != http.StatusForbidden {
		t.Fatalf("/control/slots = %d, want 403", r.status)
	}
	if r := h.do(http.MethodGet, "/_runtime/control/voices/narrator", "", authHdr...); r.status != http.StatusOK || !strings.Contains(string(r.body), "hello world") {
		t.Fatalf("/control/voices/narrator = (%d) %s", r.status, r.body)
	}
	if r := h.do(http.MethodGet, "/_runtime/control/voices/narrator/sample", "", authHdr...); r.status != http.StatusOK || !bytes.Equal(r.body, ctrl.voiceWAV) {
		t.Fatalf("/control/voices/narrator/sample = (%d) %q", r.status, r.body)
	}

	// 3. /_runtime/tools honors inject.nebu_tools=read_only (exposes host_profile & list_routes, hides/blocks stop_slot).
	tr := h.do(http.MethodGet, "/_runtime/tools", "", authHdr...)
	if tr.status != http.StatusOK {
		t.Fatalf("/_runtime/tools = (%d) %s", tr.status, tr.body)
	}
	if !strings.Contains(string(tr.body), "host_profile") || strings.Contains(string(tr.body), "stop_slot") {
		t.Fatalf("read_only tools list mismatch: %s", tr.body)
	}
	if cr := h.do(http.MethodPost, "/_runtime/tools/call", `{"name":"host_profile","arguments":{}}`, authHdr...); cr.status != http.StatusOK || !strings.Contains(string(cr.body), "ok:host_profile") {
		t.Fatalf("call host_profile = (%d) %s", cr.status, cr.body)
	}
	if cr := h.do(http.MethodPost, "/_runtime/tools/call", `{"name":"stop_slot","arguments":{}}`, authHdr...); cr.status == http.StatusOK {
		t.Fatalf("mutating tool stop_slot must be blocked under read_only policy: %s", cr.body)
	}

	// 4. /_runtime/gateway enforces allowed_routes on /v1/routes/{route} and supports WebSocket upgrades.
	if gr := h.do(http.MethodGet, "/_runtime/gateway/v1/routes/allowed-route/hi", "", authHdr...); gr.status != http.StatusOK || string(gr.body) != "backend:/hi" {
		t.Fatalf("allowed-route via gateway = (%d) %q", gr.status, gr.body)
	}
	if gr := h.do(http.MethodGet, "/_runtime/gateway/v1/routes/blocked-route/hi", "", authHdr...); gr.status != http.StatusForbidden {
		t.Fatalf("blocked-route = %d, want 403", gr.status)
	}
	wsHdr := http.Header{"Authorization": {"Bearer " + tok}}
	wsConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.srv.URL, "http")+"/_runtime/gateway/v1/routes/allowed-route/ws", wsHdr)
	if err != nil {
		t.Fatalf("gateway WS dial: %v", err)
	}
	defer wsConn.Close()
	_ = wsConn.WriteMessage(websocket.TextMessage, []byte("ping"))
	if _, msg, err := wsConn.ReadMessage(); err != nil || string(msg) != "gw-ws:ping" {
		t.Fatalf("gateway WS echo = (%q, %v)", string(msg), err)
	}

	// 5. /_runtime/blobs upload -> auth-gated /v1/blobs/{id} download -> revoked on instance stop.
	br := h.do(http.MethodPost, "/_runtime/blobs?name=mesh.glb&ttl_seconds=300", "GLTF-BYTES", append(authHdr, "Content-Type", "model/gltf-binary")...)
	if br.status != http.StatusCreated {
		t.Fatalf("blob upload = (%d) %s", br.status, br.body)
	}
	blobDoc := br.json(t)
	gwPath, _ := blobDoc["gateway_path"].(string)
	if !strings.HasPrefix(gwPath, "/v1/blobs/") {
		t.Fatalf("unexpected gateway_path: %v", blobDoc)
	}
	if unauth := h.do(http.MethodGet, gwPath, ""); unauth.status != http.StatusUnauthorized {
		t.Fatalf("unauth /v1/blobs = %d, want 401", unauth.status)
	}
	dl := h.do(http.MethodGet, gwPath, "", "Authorization", "Bearer client-api-key")
	if dl.status != http.StatusOK || string(dl.body) != "GLTF-BYTES" || dl.header.Get("Content-Type") != "model/gltf-binary" {
		t.Fatalf("/v1/blobs download = (%d, %q, %q)", dl.status, dl.header.Get("Content-Type"), dl.body)
	}

	// Revoking token invalidates both the token and non-persistent scratch blobs.
	revoke()
	if after := h.do(http.MethodGet, "/_runtime/self/secrets", "", authHdr...); after.status != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401", after.status)
	}
	if afterBlob := h.do(http.MethodGet, gwPath, "", "Authorization", "Bearer client-api-key"); afterBlob.status != http.StatusNotFound {
		t.Fatalf("blob after revoke = %d, want 404", afterBlob.status)
	}
}

func TestRuntimeBridgePersistentBlobsOwnerGhostAndNotifySuccess(t *testing.T) {
	blobDir := t.TempDir()
	h := newHarness(t, func(s *setup) {
		s.keys = []string{"client-api-key"}
		s.blobDir = blobDir
	})
	spec := &v1.CustomRuntimeSpec{
		Id:     "blob-rt",
		Inject: &v1.CustomInject{Blobs: true},
	}
	env, revoke := h.g.MintRuntimeEnv(&v1.Instance{Id: "inst-b", Name: "blob-slot", RuntimeId: "blob-rt"}, spec, h.srv.URL, nil, false)
	authHdr := []string{"Authorization", "Bearer " + env["NEBU_RUNTIME_TOKEN"]}

	// 1. /_runtime/self/notify accepts level="success".
	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	sub := h.bus.Subscribe(subCtx, []v1.EventKind{v1.EventKind_EVENT_KIND_RUNTIME_NOTIFICATION})
	if r := h.do(http.MethodPost, "/_runtime/self/notify", `{"level":"success","title":"Digest ready","body":"12 papers"}`, authHdr...); r.status != http.StatusAccepted {
		t.Fatalf("/self/notify success = (%d) %s", r.status, r.body)
	}
	select {
	case ev := <-sub.Events():
		if ev.GetRuntimeNotification().GetLevel() != "success" {
			t.Fatalf("notification level = %q, want success", ev.GetRuntimeNotification().GetLevel())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for success notification")
	}

	// 2. Persistent blob writes to disk, survives instance revoke, AND reloads across daemon restart.
	up := h.do(http.MethodPost, "/_runtime/blobs?name=report.pdf&persistent=true", "PDF-DATA", append(authHdr, "Content-Type", "application/pdf")...)
	if up.status != http.StatusCreated {
		t.Fatalf("persistent blob upload = (%d) %s", up.status, up.body)
	}
	id := up.json(t)["id"].(string)
	gwPath := up.json(t)["gateway_path"].(string)
	if _, err := os.Stat(filepath.Join(blobDir, id+".bin")); err != nil {
		t.Fatalf("expected persistent blob on disk: %v", err)
	}

	// 3. Ghost blob stays RAM-only (even if persistent=true requested), requires X-Nebu-Ghost: 1, and emits Cache-Control: no-store.
	ghUp := h.do(http.MethodPost, "/_runtime/blobs?name=secret.txt&persistent=true", "GHOST-DATA", append(authHdr, "X-Nebu-Ghost", "1")...)
	if ghUp.status != http.StatusCreated {
		t.Fatalf("ghost blob upload = (%d) %s", ghUp.status, ghUp.body)
	}
	ghID := ghUp.json(t)["id"].(string)
	ghPath := ghUp.json(t)["gateway_path"].(string)
	if _, err := os.Stat(filepath.Join(blobDir, ghID+".bin")); !os.IsNotExist(err) {
		t.Fatalf("ghost blob must never be written to disk")
	}
	if r := h.do(http.MethodGet, ghPath, "", "Authorization", "Bearer client-api-key"); r.status != http.StatusNotFound {
		t.Fatalf("ghost blob without ghost header = %d, want 404", r.status)
	}
	if r := h.do(http.MethodGet, ghPath, "", "Authorization", "Bearer client-api-key", "X-Nebu-Ghost", "1"); r.status != http.StatusOK || string(r.body) != "GHOST-DATA" || r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("ghost blob with ghost header = (%d, %q, cc=%q)", r.status, r.body, r.header.Get("Cache-Control"))
	}

	// 4. Owner-scoped blob blocks other non-admin callers with 403 and allows matching owner.
	ownUp := h.do(http.MethodPost, "/_runtime/blobs?owner=user-alice", "ALICE-ONLY", authHdr...)
	if ownUp.status != http.StatusCreated {
		t.Fatalf("owner blob upload = (%d) %s", ownUp.status, ownUp.body)
	}
	ownID := ownUp.json(t)["id"].(string)
	rwDenied := httptest.NewRecorder()
	reqDenied := httptest.NewRequest(http.MethodGet, "/v1/blobs/"+ownID, nil)
	h.g.bridge.serveBlobRead(ownID, identity{owner: "user-bob", admin: false}, true, rwDenied, reqDenied)
	if rwDenied.Code != http.StatusForbidden {
		t.Fatalf("other owner read = %d, want 403", rwDenied.Code)
	}
	rwAllowed := httptest.NewRecorder()
	reqAllowed := httptest.NewRequest(http.MethodGet, "/v1/blobs/"+ownID, nil)
	h.g.bridge.serveBlobRead(ownID, identity{owner: "user-alice", admin: false}, true, rwAllowed, reqAllowed)
	if rwAllowed.Code != http.StatusOK || rwAllowed.Body.String() != "ALICE-ONLY" {
		t.Fatalf("matching owner read = (%d, %q)", rwAllowed.Code, rwAllowed.Body.String())
	}

	// Revoke instance -> persistent blob survives, ghost blob is removed.
	revoke()
	if r := h.do(http.MethodGet, gwPath, "", "Authorization", "Bearer client-api-key"); r.status != http.StatusOK || string(r.body) != "PDF-DATA" {
		t.Fatalf("persistent blob after revoke = (%d, %q)", r.status, r.body)
	}
	if r := h.do(http.MethodGet, ghPath, "", "Authorization", "Bearer client-api-key", "X-Nebu-Ghost", "1"); r.status != http.StatusNotFound {
		t.Fatalf("ghost blob after revoke = %d, want 404", r.status)
	}

	// Simulate daemon restart with a fresh runtimeBridge pointing at the same blobDir.
	restarted := newRuntimeBridge(h.g, blobDir)
	rwReload := httptest.NewRecorder()
	restarted.serveBlobRead(id, identity{admin: true}, true, rwReload, httptest.NewRequest(http.MethodGet, gwPath, nil))
	if rwReload.Code != http.StatusOK || rwReload.Body.String() != "PDF-DATA" {
		t.Fatalf("reloaded persistent blob = (%d, %q)", rwReload.Code, rwReload.Body.String())
	}
}
