package gateway

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/tools"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	runtimePrefix     = "/_runtime/"
	blobsGatewayPath  = "/v1/blobs/"
	runtimeTokenPfx   = "nebu_rt_"
	callDepthHeader   = "X-Nebu-Call-Depth"
	maxCallDepth      = 8
	blobTTL           = 15 * time.Minute
	maxBlobTTL        = 24 * time.Hour
	maxBlobBytes      = 64 << 20  // 64 MiB per blob
	maxTotalBlobBytes = 256 << 20 // 256 MiB total scratch capacity
)

// RuntimeControl supplies daemon-level self-reporting and control-plane introspection to /_runtime/*.
type RuntimeControl interface {
	InstanceSecrets(instanceID string) map[string]string
	PatchInventory(ctx context.Context, instanceID string, rawJSON []byte) (any, error)
	UpdateSelfStatus(instanceID, phase string, progress float64, message string) error
	UpdateSelfMetrics(instanceID string, metrics map[string]float64) error

	HostProfile(ctx context.Context) (any, error)
	ListRoutes(ctx context.Context) (any, error)
	ListSlots(ctx context.Context) (any, error)
	ListInstances(ctx context.Context) (any, error)
	ListModels(ctx context.Context) (any, error)
	ListVoices(ctx context.Context) (any, error)
	GetVoice(ctx context.Context, nameOrID string) (meta any, clip []byte, mediaType string, err error)
}

// NebuToolsBridge invokes Nebu's own MCP server tools in-process for inject.nebu_tools.
type NebuToolsBridge interface {
	List(ctx context.Context) ([]tools.Tool, error)
	Call(ctx context.Context, name string, args json.RawMessage) (*tools.Result, error)
}

// runtimeGrant defines the narrow capabilities granted to one live custom runtime instance.
type runtimeGrant struct {
	token             string
	instanceID        string
	routeName         string
	runtimeID         string
	slotID            string
	allowGateway      bool
	allowedRoutes     []string
	allowTools        bool
	toolServers       []string
	mutatingTools     bool
	nebuToolsPolicy   v1.CustomNebuToolsPolicy
	nebuToolAllowlist []string
	controlScopes     map[string]bool
	allowBlobs        bool
}

func (gr *runtimeGrant) hasControl(scope string) bool {
	if len(gr.controlScopes) == 0 {
		return false
	}
	return gr.controlScopes["*"] || gr.controlScopes[scope]
}

func (gr *runtimeGrant) hasNebuTools() bool {
	return gr.nebuToolsPolicy != v1.CustomNebuToolsPolicy_CUSTOM_NEBU_TOOLS_POLICY_UNSPECIFIED &&
		gr.nebuToolsPolicy != v1.CustomNebuToolsPolicy_CUSTOM_NEBU_TOOLS_POLICY_NONE
}

type runtimeBlob struct {
	id          string
	instanceID  string
	owner       string
	ghost       bool
	name        string
	contentType string
	sizeBytes   int64
	data        []byte
	diskPath    string
	persistent  bool
	expiresAt   time.Time
}

type blobMetaDisk struct {
	ID          string    `json:"id"`
	InstanceID  string    `json:"instance_id,omitempty"`
	Owner       string    `json:"owner,omitempty"`
	Name        string    `json:"name,omitempty"`
	ContentType string    `json:"content_type"`
	SizeBytes   int64     `json:"size_bytes"`
	ExpiresAt   time.Time `json:"expires_at"`
}

type runtimeBridge struct {
	g          *Gateway
	mu         sync.RWMutex
	grants     map[string]*runtimeGrant // token -> grant
	byInstance map[string]string        // instanceID -> token
	control    RuntimeControl
	nebuTools  NebuToolsBridge

	blobMu    sync.Mutex
	blobDir   string
	blobs     map[string]*runtimeBlob
	blobBytes int64
}

func newRuntimeBridge(g *Gateway, blobDir string) *runtimeBridge {
	b := &runtimeBridge{
		g:          g,
		grants:     map[string]*runtimeGrant{},
		byInstance: map[string]string{},
		blobDir:    strings.TrimSpace(blobDir),
		blobs:      map[string]*runtimeBlob{},
	}
	if b.blobDir != "" {
		b.loadPersistentBlobs()
	}
	return b
}

// loadPersistentBlobs restores unexpired persistent runtime blobs from disk across daemon restarts.
func (b *runtimeBridge) loadPersistentBlobs() {
	entries, err := os.ReadDir(b.blobDir)
	if err != nil {
		return
	}
	now := time.Now()
	b.blobMu.Lock()
	defer b.blobMu.Unlock()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		metaPath := filepath.Join(b.blobDir, entry.Name())
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			continue
		}
		var meta blobMetaDisk
		if json.Unmarshal(raw, &meta) != nil || meta.ID == "" {
			continue
		}
		dataPath := filepath.Join(b.blobDir, meta.ID+".bin")
		if now.After(meta.ExpiresAt) {
			_ = os.Remove(metaPath)
			_ = os.Remove(dataPath)
			continue
		}
		st, err := os.Stat(dataPath)
		if err != nil {
			_ = os.Remove(metaPath)
			continue
		}
		b.blobs[meta.ID] = &runtimeBlob{
			id:          meta.ID,
			instanceID:  meta.InstanceID,
			owner:       meta.Owner,
			name:        meta.Name,
			contentType: cmp.Or(meta.ContentType, "application/octet-stream"),
			sizeBytes:   st.Size(),
			diskPath:    dataPath,
			persistent:  true,
			expiresAt:   meta.ExpiresAt,
		}
	}
}

func (b *runtimeBridge) removeDiskBlobLocked(bl *runtimeBlob) {
	if bl == nil || bl.diskPath == "" {
		return
	}
	_ = os.Remove(bl.diskPath)
	if b.blobDir != "" && bl.id != "" {
		_ = os.Remove(filepath.Join(b.blobDir, bl.id+".json"))
	}
}

// SetRuntimeControl wires the daemon control-plane and self-reporting callbacks into /_runtime/*.
func (g *Gateway) SetRuntimeControl(c RuntimeControl) {
	if g == nil || g.bridge == nil {
		return
	}
	g.bridge.mu.Lock()
	g.bridge.control = c
	g.bridge.mu.Unlock()
}

// SetNebuTools wires Nebu's own in-process MCP tool bridge for inject.nebu_tools.
func (g *Gateway) SetNebuTools(n NebuToolsBridge) {
	if g == nil || g.bridge == nil {
		return
	}
	g.bridge.mu.Lock()
	g.bridge.nebuTools = n
	g.bridge.mu.Unlock()
}

// MintRuntimeEnv creates an ephemeral, instance-scoped NEBU_RUNTIME_TOKEN and returns the
// injected NEBU_* URLs along with a revoke callback to invalidate the token and scratch blobs on stop.
func (g *Gateway) MintRuntimeEnv(rec *v1.Instance, spec *v1.CustomRuntimeSpec, baseURL string, toolServers []string, mutatingTools bool) (map[string]string, func()) {
	if g == nil || g.bridge == nil || spec == nil {
		return nil, nil
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, nil
	}
	inj := spec.GetInject()
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	token := runtimeTokenPfx + hex.EncodeToString(raw[:])

	controlScopes := map[string]bool{}
	for _, sc := range inj.GetControl() {
		s := strings.ToLower(strings.TrimSpace(sc))
		if s != "" {
			controlScopes[s] = true
		}
	}

	grant := &runtimeGrant{
		token:             token,
		instanceID:        rec.GetId(),
		routeName:         rec.GetName(),
		runtimeID:         rec.GetRuntimeId(),
		slotID:            rec.GetSlotId(),
		allowGateway:      inj.GetGateway(),
		allowedRoutes:     append([]string(nil), inj.GetAllowedRoutes()...),
		allowTools:        inj.GetTools(),
		toolServers:       append([]string(nil), toolServers...),
		mutatingTools:     mutatingTools,
		nebuToolsPolicy:   inj.GetNebuTools(),
		nebuToolAllowlist: append([]string(nil), inj.GetNebuToolAllowlist()...),
		controlScopes:     controlScopes,
		allowBlobs:        inj.GetBlobs(),
	}

	b := g.bridge
	b.mu.Lock()
	if oldTok, existed := b.byInstance[grant.instanceID]; existed {
		delete(b.grants, oldTok)
	}
	b.grants[token] = grant
	b.byInstance[grant.instanceID] = token
	b.mu.Unlock()

	env := map[string]string{
		"NEBU_RUNTIME_TOKEN": token,
		"NEBU_SELF_URL":      baseURL + "/_runtime/self",
	}
	if grant.allowGateway {
		env["NEBU_GATEWAY_URL"] = baseURL + "/_runtime/gateway"
	}
	if grant.allowTools || grant.hasNebuTools() {
		env["NEBU_TOOLS_URL"] = baseURL + "/_runtime/tools"
		env["NEBU_TOOLS_MCP_URL"] = baseURL + "/_runtime/tools/mcp"
	}
	if grant.allowBlobs {
		env["NEBU_BLOBS_URL"] = baseURL + "/_runtime/blobs"
	}
	if len(grant.controlScopes) > 0 {
		env["NEBU_CONTROL_URL"] = baseURL + "/_runtime/control"
	}

	revoke := func() {
		b.revoke(grant.instanceID, token)
	}
	return env, revoke
}

// RuntimeBridgeHandler returns the HTTP handler serving /_runtime/* endpoints authenticated
// strictly by active ephemeral NEBU_RUNTIME_TOKEN grants.
func (g *Gateway) RuntimeBridgeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g == nil || g.bridge == nil {
			http.NotFound(w, r)
			return
		}
		g.bridge.serveHTTP(w, r)
	})
}

// serveGatewayBlob serves runtime blobs at GET /v1/blobs/{id} behind standard gateway authentication.
func (g *Gateway) serveGatewayBlob(w http.ResponseWriter, r *http.Request) {
	if g == nil || g.bridge == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, blobsGatewayPath)
	id = strings.TrimSpace(strings.Trim(id, "/"))
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	g.bridge.serveBlobRead(id, identityOf(r), true, w, r)
}

func (b *runtimeBridge) revoke(instanceID, token string) {
	b.mu.Lock()
	delete(b.grants, token)
	if b.byInstance[instanceID] == token {
		delete(b.byInstance, instanceID)
	}
	b.mu.Unlock()

	b.blobMu.Lock()
	for id, bl := range b.blobs {
		if bl.instanceID == instanceID && !bl.persistent {
			b.blobBytes -= int64(len(bl.data))
			delete(b.blobs, id)
		}
	}
	b.blobMu.Unlock()
}

func (b *runtimeBridge) close() {
	b.mu.Lock()
	clear(b.grants)
	clear(b.byInstance)
	b.mu.Unlock()
	b.blobMu.Lock()
	clear(b.blobs)
	b.blobBytes = 0
	b.blobMu.Unlock()
}

func (b *runtimeBridge) authenticate(r *http.Request) (*runtimeGrant, bool) {
	tok := auth.Bearer(r.Header)
	if tok == "" {
		// Allow query token for WebSocket/SSE clients unable to attach Authorization headers.
		tok = strings.TrimSpace(r.URL.Query().Get("runtime_token"))
	}
	if !strings.HasPrefix(tok, runtimeTokenPfx) {
		return nil, false
	}
	b.mu.RLock()
	grant, ok := b.grants[tok]
	b.mu.RUnlock()
	return grant, ok
}

func (b *runtimeBridge) getControl() RuntimeControl {
	b.mu.RLock()
	c := b.control
	b.mu.RUnlock()
	return c
}

func (b *runtimeBridge) getNebuTools() NebuToolsBridge {
	b.mu.RLock()
	n := b.nebuTools
	b.mu.RUnlock()
	return n
}

func (b *runtimeBridge) serveHTTP(w http.ResponseWriter, r *http.Request) {
	grant, ok := b.authenticate(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="nebu-runtime"`)
		http.Error(w, "invalid or revoked runtime token", http.StatusUnauthorized)
		return
	}
	sub := strings.TrimPrefix(r.URL.Path, runtimePrefix)
	switch {
	case sub == "self" || strings.HasPrefix(sub, "self/"):
		b.serveSelf(grant, sub, w, r)
	case sub == "control" || strings.HasPrefix(sub, "control/"):
		b.serveControl(grant, sub, w, r)
	case sub == "tools/mcp":
		b.serveToolsMCP(grant, w, r)
	case sub == "tools" || strings.HasPrefix(sub, "tools/"):
		b.serveToolsREST(grant, sub, w, r)
	case sub == "gateway" || strings.HasPrefix(sub, "gateway/"):
		b.serveGateway(grant, sub, w, r)
	case sub == "blobs" || strings.HasPrefix(sub, "blobs/"):
		b.serveBlobs(grant, sub, w, r)
	default:
		http.NotFound(w, r)
	}
}

// serveSelf implements /_runtime/self/{inventory,status,metrics,notify,secrets},
// always accessible to any running custom instance with its active NEBU_RUNTIME_TOKEN.
func (b *runtimeBridge) serveSelf(grant *runtimeGrant, sub string, w http.ResponseWriter, r *http.Request) {
	ctrl := b.getControl()
	endpoint := strings.TrimPrefix(sub, "self")
	endpoint = strings.Trim(endpoint, "/")
	switch endpoint {
	case "inventory":
		if r.Method != http.MethodPatch && r.Method != http.MethodPost && r.Method != http.MethodPut {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if ctrl == nil {
			http.Error(w, "runtime self-reporting is unavailable", http.StatusServiceUnavailable)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		updated, err := ctrl.PatchInventory(r.Context(), grant.instanceID, raw)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"inventory": updated})

	case "status":
		if r.Method != http.MethodPost && r.Method != http.MethodPatch && r.Method != http.MethodPut {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if ctrl == nil {
			http.Error(w, "runtime self-reporting is unavailable", http.StatusServiceUnavailable)
			return
		}
		var req struct {
			Phase    string  `json:"phase"`
			Progress float64 `json:"progress"`
			Message  string  `json:"message"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&req); err != nil {
			http.Error(w, "invalid status payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := ctrl.UpdateSelfStatus(grant.instanceID, req.Phase, req.Progress, req.Message); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "metrics":
		if r.Method != http.MethodPost && r.Method != http.MethodPatch && r.Method != http.MethodPut {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if ctrl == nil {
			http.Error(w, "runtime self-reporting is unavailable", http.StatusServiceUnavailable)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 512<<10))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var wrapped struct {
			Metrics map[string]float64 `json:"metrics"`
		}
		var metrics map[string]float64
		if json.Unmarshal(raw, &wrapped) == nil && len(wrapped.Metrics) > 0 {
			metrics = wrapped.Metrics
		} else {
			if err := json.Unmarshal(raw, &metrics); err != nil {
				http.Error(w, "invalid metrics payload: "+err.Error(), http.StatusBadRequest)
				return
			}
		}
		if err := ctrl.UpdateSelfMetrics(grant.instanceID, metrics); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(metrics)})

	case "notify":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Level  string `json:"level"`
			Title  string `json:"title"`
			Body   string `json:"body"`
			Link   string `json:"link"`
			BlobID string `json:"blob_id"`
			Data   any    `json:"data"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 512<<10)).Decode(&req); err != nil {
			http.Error(w, "invalid notify payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		level := strings.ToLower(strings.TrimSpace(req.Level))
		switch level {
		case "", "info", "success", "warning", "error":
			if level == "" {
				level = "info"
			}
		default:
			http.Error(w, "level must be info, success, warning, or error", http.StatusBadRequest)
			return
		}
		var dataJSON string
		if req.Data != nil {
			if raw, err := json.Marshal(req.Data); err == nil {
				dataJSON = string(raw)
			}
		}
		note := &v1.RuntimeNotification{
			InstanceId: grant.instanceID,
			RouteName:  grant.routeName,
			RuntimeId:  grant.runtimeID,
			Level:      level,
			Title:      strings.TrimSpace(req.Title),
			Body:       strings.TrimSpace(req.Body),
			Link:       strings.TrimSpace(req.Link),
			BlobId:     strings.TrimSpace(req.BlobID),
			DataJson:   dataJSON,
			At:         timestamppb.Now(),
		}
		if b.g.events != nil {
			b.g.events.Publish(v1.EventKind_EVENT_KIND_RUNTIME_NOTIFICATION, v1.EventAction_EVENT_ACTION_CREATED, grant.instanceID, note)
		}
		writeBridgeJSON(w, http.StatusAccepted, map[string]any{"ok": true})

	case "secrets":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		secrets := map[string]string{}
		if ctrl != nil {
			if got := ctrl.InstanceSecrets(grant.instanceID); got != nil {
				secrets = got
			}
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"secrets": secrets})

	default:
		http.NotFound(w, r)
	}
}

// serveControl implements /_runtime/control/{host,routes,slots,instances,models,voices,events},
// gated by the runtime's declared inject.control scopes.
func (b *runtimeBridge) serveControl(grant *runtimeGrant, sub string, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctrl := b.getControl()
	endpoint := strings.Trim(strings.TrimPrefix(sub, "control"), "/")
	requireScope := func(scope string) bool {
		if !grant.hasControl(scope) {
			http.Error(w, fmt.Sprintf("control scope %q is not granted to this runtime", scope), http.StatusForbidden)
			return false
		}
		return true
	}

	switch {
	case endpoint == "host":
		if !requireScope("host") {
			return
		}
		if ctrl == nil {
			http.Error(w, "control bridge unavailable", http.StatusServiceUnavailable)
			return
		}
		data, err := ctrl.HostProfile(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeBridgeJSON(w, http.StatusOK, data)

	case endpoint == "routes":
		if !requireScope("routes") {
			return
		}
		if ctrl == nil {
			http.Error(w, "control bridge unavailable", http.StatusServiceUnavailable)
			return
		}
		data, err := ctrl.ListRoutes(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"routes": data})

	case endpoint == "slots":
		if !requireScope("slots") {
			return
		}
		if ctrl == nil {
			http.Error(w, "control bridge unavailable", http.StatusServiceUnavailable)
			return
		}
		data, err := ctrl.ListSlots(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"slots": data})

	case endpoint == "instances":
		if !requireScope("instances") {
			return
		}
		if ctrl == nil {
			http.Error(w, "control bridge unavailable", http.StatusServiceUnavailable)
			return
		}
		data, err := ctrl.ListInstances(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"instances": data})

	case endpoint == "models":
		if !requireScope("models") {
			return
		}
		if ctrl == nil {
			http.Error(w, "control bridge unavailable", http.StatusServiceUnavailable)
			return
		}
		data, err := ctrl.ListModels(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"models": data})

	case endpoint == "voices":
		if !requireScope("voices") {
			return
		}
		if ctrl == nil {
			http.Error(w, "control bridge unavailable", http.StatusServiceUnavailable)
			return
		}
		data, err := ctrl.ListVoices(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"voices": data})

	case strings.HasPrefix(endpoint, "voices/"):
		if !requireScope("voices") {
			return
		}
		if ctrl == nil {
			http.Error(w, "control bridge unavailable", http.StatusServiceUnavailable)
			return
		}
		rest := strings.TrimPrefix(endpoint, "voices/")
		wantSample := false
		if strings.HasSuffix(rest, "/sample") {
			wantSample = true
			rest = strings.TrimSuffix(rest, "/sample")
		}
		name, _ := url.PathUnescape(strings.Trim(rest, "/"))
		if name == "" {
			http.NotFound(w, r)
			return
		}
		meta, clip, mediaType, err := ctrl.GetVoice(r.Context(), name)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		if wantSample {
			if len(clip) == 0 {
				http.Error(w, "voice has no reference audio sample", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", cmp.Or(mediaType, "audio/wav"))
			w.Header().Set("Content-Length", strconv.Itoa(len(clip)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(clip)
			return
		}
		writeBridgeJSON(w, http.StatusOK, meta)

	case endpoint == "events":
		if !requireScope("events") {
			return
		}
		b.serveControlEvents(grant, w, r)

	default:
		http.NotFound(w, r)
	}
}

func (b *runtimeBridge) serveControlEvents(grant *runtimeGrant, w http.ResponseWriter, r *http.Request) {
	if b.g.events == nil {
		http.Error(w, "event bus unavailable", http.StatusServiceUnavailable)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	// Build allowed kinds based on granted scopes, then intersect with optional ?kinds=... query filter.
	allowed := map[v1.EventKind]bool{
		v1.EventKind_EVENT_KIND_TASK:                 true,
		v1.EventKind_EVENT_KIND_RUNTIME_NOTIFICATION: true,
	}
	if grant.hasControl("host") {
		allowed[v1.EventKind_EVENT_KIND_HOST] = true
	}
	if grant.hasControl("routes") {
		allowed[v1.EventKind_EVENT_KIND_ROUTE] = true
		allowed[v1.EventKind_EVENT_KIND_POOL] = true
	}
	if grant.hasControl("slots") {
		allowed[v1.EventKind_EVENT_KIND_SLOT] = true
	}
	if grant.hasControl("instances") {
		allowed[v1.EventKind_EVENT_KIND_INSTANCE] = true
	}
	if grant.hasControl("models") {
		allowed[v1.EventKind_EVENT_KIND_MODEL] = true
		allowed[v1.EventKind_EVENT_KIND_STORE] = true
	}
	if grant.hasControl("voices") {
		allowed[v1.EventKind_EVENT_KIND_VOICE] = true
	}
	if grant.hasControl("*") {
		allowed[v1.EventKind_EVENT_KIND_BENCHMARK] = true
		allowed[v1.EventKind_EVENT_KIND_CUSTOM_RUNTIME] = true
		allowed[v1.EventKind_EVENT_KIND_TOOL_SERVER] = true
	}

	var requested map[string]bool
	if raw := strings.TrimSpace(r.URL.Query().Get("kinds")); raw != "" {
		requested = map[string]bool{}
		for part := range strings.SplitSeq(raw, ",") {
			if p := strings.ToLower(strings.TrimSpace(part)); p != "" {
				requested[p] = true
			}
		}
	}
	var kinds []v1.EventKind
	for k := range allowed {
		short := strings.ToLower(strings.TrimPrefix(k.String(), "EVENT_KIND_"))
		if len(requested) == 0 || requested[short] {
			kinds = append(kinds, k)
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()

	sub := b.g.events.Subscribe(r.Context(), kinds)
	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	marshaler := protojson.MarshalOptions{UseProtoNames: true}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev := <-sub.Events():
			if ev == nil {
				continue
			}
			raw, err := marshaler.Marshal(ev)
			if err != nil {
				continue
			}
			kindName := strings.ToLower(strings.TrimPrefix(ev.GetKind().String(), "EVENT_KIND_"))
			if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.GetSeq(), kindName, raw); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

type bridgeToolTarget struct {
	server    tools.Server
	nebuTools NebuToolsBridge
}

func (b *runtimeBridge) allowedTools(ctx context.Context, grant *runtimeGrant) ([]tools.Tool, map[string]bridgeToolTarget) {
	var list []tools.Tool
	owners := map[string]bridgeToolTarget{}

	if grant.allowTools && b.g.tools != nil && len(grant.toolServers) > 0 {
		for _, ref := range grant.toolServers {
			srv, err := b.g.tools.Server(ctx, ref)
			if err != nil {
				continue
			}
			for _, t := range tools.Offered(srv, grant.mutatingTools) {
				if _, dup := owners[t.Name]; dup {
					continue
				}
				owners[t.Name] = bridgeToolTarget{server: srv}
				list = append(list, t)
			}
		}
	}

	if grant.hasNebuTools() {
		if nt := b.getNebuTools(); nt != nil {
			if nlist, err := nt.List(ctx); err == nil {
				for _, t := range nlist {
					if !nebuToolAllowed(grant, t) {
						continue
					}
					if _, dup := owners[t.Name]; dup {
						continue
					}
					owners[t.Name] = bridgeToolTarget{nebuTools: nt}
					list = append(list, t)
				}
			}
		}
	}
	return list, owners
}

func nebuToolAllowed(grant *runtimeGrant, t tools.Tool) bool {
	switch grant.nebuToolsPolicy {
	case v1.CustomNebuToolsPolicy_CUSTOM_NEBU_TOOLS_POLICY_OPERATE:
		return true
	case v1.CustomNebuToolsPolicy_CUSTOM_NEBU_TOOLS_POLICY_READ_ONLY:
		return t.ReadOnly || slices.Contains(grant.nebuToolAllowlist, t.Name)
	case v1.CustomNebuToolsPolicy_CUSTOM_NEBU_TOOLS_POLICY_ALLOWLIST:
		return slices.Contains(grant.nebuToolAllowlist, t.Name)
	default:
		return false
	}
}

func (b *runtimeBridge) callBridgeTool(ctx context.Context, target bridgeToolTarget, name string, args json.RawMessage) (*tools.Result, error) {
	if target.nebuTools != nil {
		return target.nebuTools.Call(ctx, name, args)
	}
	return target.server.Call(ctx, tools.Call{Name: name, Args: args})
}

func (b *runtimeBridge) serveToolsREST(grant *runtimeGrant, sub string, w http.ResponseWriter, r *http.Request) {
	if !grant.allowTools && !grant.hasNebuTools() {
		http.Error(w, "tool injection is not enabled for this runtime", http.StatusForbidden)
		return
	}
	if sub == "tools" || sub == "tools/" {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		list, _ := b.allowedTools(r.Context(), grant)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"tools": tools.Infos(list)})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	toolName := strings.TrimPrefix(sub, "tools/")
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	_, owners := b.allowedTools(r.Context(), grant)
	target, ok := owners[toolName]
	if !ok && toolName == "call" {
		var envelope struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if jerr := json.Unmarshal(raw, &envelope); jerr != nil || strings.TrimSpace(envelope.Name) == "" {
			http.Error(w, "invalid tool call envelope: name is required", http.StatusBadRequest)
			return
		}
		toolName = strings.TrimSpace(envelope.Name)
		raw = envelope.Arguments
		target, ok = owners[toolName]
	}
	if !ok {
		http.Error(w, fmt.Sprintf("tool %q is not granted to this runtime", toolName), http.StatusForbidden)
		return
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte("{}")
	}
	res, callErr := b.callBridgeTool(r.Context(), target, toolName, raw)
	w.Header().Set("Content-Type", "application/json")
	if res == nil {
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]any{"failed": true, "error": fmt.Sprint(callErr)})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"failed": res.Failed || callErr != nil,
		"parts":  tools.ToParts(res),
	})
}

// serveToolsMCP implements a scoped JSON-RPC 2.0 MCP Streamable HTTP endpoint for the runtime.
func (b *runtimeBridge) serveToolsMCP(grant *runtimeGrant, w http.ResponseWriter, r *http.Request) {
	if !grant.allowTools && !grant.hasNebuTools() {
		http.Error(w, "tool injection is not enabled for this runtime", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var rpc struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      any             `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&rpc); err != nil {
		http.Error(w, "invalid JSON-RPC body", http.StatusBadRequest)
		return
	}
	writeResult := func(result any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
	}
	writeErr := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": code, "message": msg}})
	}

	switch rpc.Method {
	case "initialize":
		writeResult(map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "nebu-runtime-tools", "version": "1.0"},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		list, _ := b.allowedTools(r.Context(), grant)
		out := make([]map[string]any, 0, len(list))
		for _, t := range list {
			var schema any
			_ = json.Unmarshal(t.Schema, &schema)
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			out = append(out, map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"inputSchema": schema,
				"annotations": map[string]any{
					"readOnlyHint": t.ReadOnly,
				},
			})
		}
		writeResult(map[string]any{"tools": out})
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(rpc.Params, &p); err != nil {
			writeErr(-32602, "invalid params")
			return
		}
		_, owners := b.allowedTools(r.Context(), grant)
		target, ok := owners[p.Name]
		if !ok {
			writeErr(-32602, fmt.Sprintf("tool %q is not granted to this runtime", p.Name))
			return
		}
		args := p.Arguments
		if len(bytes.TrimSpace(args)) == 0 {
			args = json.RawMessage("{}")
		}
		res, callErr := b.callBridgeTool(r.Context(), target, p.Name, args)
		if res == nil {
			writeErr(-32000, fmt.Sprint(callErr))
			return
		}
		content := make([]map[string]any, 0, len(res.Parts))
		for _, part := range res.Parts {
			switch part.Type {
			case "image":
				content = append(content, map[string]any{"type": "image", "mimeType": part.MediaType, "data": part.Data})
			case "audio":
				content = append(content, map[string]any{"type": "audio", "mimeType": part.MediaType, "data": part.Data})
			case "resource":
				content = append(content, map[string]any{"type": "resource", "resource": map[string]any{"uri": part.URI, "mimeType": part.MediaType, "blob": part.Data, "text": part.Text}})
			default:
				content = append(content, map[string]any{"type": "text", "text": part.Text})
			}
		}
		writeResult(map[string]any{"content": content, "isError": res.Failed || callErr != nil})
	default:
		writeErr(-32601, "method not found: "+rpc.Method)
	}
}

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket")
}

func routeFromGenericPath(targetPath string) string {
	rest, ok := strings.CutPrefix(targetPath, "/v1/routes/")
	if !ok {
		return ""
	}
	seg, _, _ := strings.Cut(rest, "/")
	if decoded, err := url.PathUnescape(seg); err == nil {
		return strings.TrimSpace(decoded)
	}
	return strings.TrimSpace(seg)
}

func (b *runtimeBridge) serveGateway(grant *runtimeGrant, sub string, w http.ResponseWriter, r *http.Request) {
	if !grant.allowGateway {
		http.Error(w, "gateway injection is not enabled for this runtime", http.StatusForbidden)
		return
	}
	depth, _ := strconv.Atoi(strings.TrimSpace(r.Header.Get(callDepthHeader)))
	if depth >= maxCallDepth {
		http.Error(w, fmt.Sprintf("maximum runtime gateway call depth (%d) exceeded", maxCallDepth), http.StatusLoopDetected)
		return
	}

	targetPath := strings.TrimPrefix(sub, "gateway")
	if targetPath == "" || !strings.HasPrefix(targetPath, "/") {
		targetPath = "/" + targetPath
	}

	// Enforce allowed_routes across headers, query ?model=, /v1/routes/{route}, and JSON body.
	var bodyCopy []byte
	if len(grant.allowedRoutes) > 0 && targetPath != "/v1/models" && targetPath != "/health" {
		routeName := strings.TrimSpace(r.Header.Get("X-Nebu-Model"))
		if routeName == "" {
			routeName = routeFromGenericPath(targetPath)
		}
		if routeName == "" {
			routeName = strings.TrimSpace(r.URL.Query().Get("model"))
		}
		if routeName == "" && !isWebSocketUpgrade(r) && r.Body != nil {
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
			bodyCopy = raw
			var m struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(raw, &m)
			routeName = strings.TrimSpace(m.Model)
		}
		if routeName != "" && !slices.Contains(grant.allowedRoutes, routeName) {
			http.Error(w, fmt.Sprintf("route %q is not in allowed_routes for this runtime", routeName), http.StatusForbidden)
			return
		}
	}

	fwd := r.Clone(context.WithValue(r.Context(), localKey{}, true))
	fwd.URL.Path = targetPath
	fwd.URL.RawPath = ""
	fwd.Header.Del("Authorization")
	fwd.Header.Del("X-Api-Key")
	fwd.Header.Set(callDepthHeader, strconv.Itoa(depth+1))
	if bodyCopy != nil {
		fwd.Body = io.NopCloser(bytes.NewReader(bodyCopy))
		fwd.ContentLength = int64(len(bodyCopy))
	}
	b.g.Handler().ServeHTTP(w, fwd)
}

func (b *runtimeBridge) serveBlobs(grant *runtimeGrant, sub string, w http.ResponseWriter, r *http.Request) {
	if !grant.allowBlobs {
		http.Error(w, "blob exchange is not enabled for this runtime", http.StatusForbidden)
		return
	}
	b.reapExpiredBlobs()
	if sub == "blobs" || sub == "blobs/" {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxBlobBytes+1))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(raw) > maxBlobBytes {
			http.Error(w, fmt.Sprintf("blob exceeds %d byte limit", maxBlobBytes), http.StatusRequestEntityTooLarge)
			return
		}
		var idBytes [12]byte
		_, _ = rand.Read(idBytes[:])
		id := hex.EncodeToString(idBytes[:])
		ct := cmp.Or(strings.TrimSpace(r.Header.Get("Content-Type")), "application/octet-stream")
		name := strings.TrimSpace(cmp.Or(r.Header.Get("X-Nebu-Blob-Name"), r.URL.Query().Get("name")))
		if name != "" {
			name = filepath.Base(name)
		}
		ttl := blobTTL
		if ttlStr := strings.TrimSpace(cmp.Or(r.Header.Get("X-Nebu-Blob-TTL"), r.URL.Query().Get("ttl_seconds"))); ttlStr != "" {
			if secs, err := strconv.Atoi(ttlStr); err == nil && secs > 0 {
				ttl = min(time.Duration(secs)*time.Second, maxBlobTTL)
			}
		}
		owner := strings.TrimSpace(cmp.Or(r.Header.Get("X-Nebu-Blob-Owner"), r.URL.Query().Get("owner")))
		ghost := isGhostRequest(r)
		persistent := strings.EqualFold(strings.TrimSpace(cmp.Or(r.Header.Get("X-Nebu-Blob-Persistent"), r.URL.Query().Get("persistent"))), "true") ||
			strings.TrimSpace(r.URL.Query().Get("persistent")) == "1"
		if ghost {
			// Ghost blobs never touch disk and always stay ephemeral in RAM.
			persistent = false
		}
		if persistent && ttl == blobTTL {
			ttl = maxBlobTTL
		}
		expiresAt := time.Now().Add(ttl)

		bl := &runtimeBlob{
			id:          id,
			instanceID:  grant.instanceID,
			owner:       owner,
			ghost:       ghost,
			name:        name,
			contentType: ct,
			sizeBytes:   int64(len(raw)),
			persistent:  persistent,
			expiresAt:   expiresAt,
		}

		if persistent && b.blobDir != "" {
			if err := os.MkdirAll(b.blobDir, 0o700); err != nil {
				http.Error(w, "create persistent blob dir: "+err.Error(), http.StatusInternalServerError)
				return
			}
			dataPath := filepath.Join(b.blobDir, id+".bin")
			metaPath := filepath.Join(b.blobDir, id+".json")
			if err := os.WriteFile(dataPath, raw, 0o600); err != nil {
				http.Error(w, "write persistent blob: "+err.Error(), http.StatusInternalServerError)
				return
			}
			metaRaw, _ := json.Marshal(blobMetaDisk{
				ID:          id,
				InstanceID:  grant.instanceID,
				Owner:       owner,
				Name:        name,
				ContentType: ct,
				SizeBytes:   int64(len(raw)),
				ExpiresAt:   expiresAt,
			})
			if err := os.WriteFile(metaPath, metaRaw, 0o600); err != nil {
				_ = os.Remove(dataPath)
				http.Error(w, "write persistent blob metadata: "+err.Error(), http.StatusInternalServerError)
				return
			}
			bl.diskPath = dataPath
			b.blobMu.Lock()
			b.blobs[id] = bl
			b.blobMu.Unlock()
		} else {
			bl.data = raw
			b.blobMu.Lock()
			if b.blobBytes+int64(len(raw)) > maxTotalBlobBytes {
				b.blobMu.Unlock()
				http.Error(w, "runtime scratch blob store is full", http.StatusInsufficientStorage)
				return
			}
			b.blobs[id] = bl
			b.blobBytes += int64(len(raw))
			b.blobMu.Unlock()
		}

		writeBridgeJSON(w, http.StatusCreated, map[string]any{
			"id":           id,
			"uri":          "nebu-blob://" + id,
			"path":         "/_runtime/blobs/" + id,
			"gateway_path": blobsGatewayPath + id,
			"name":         name,
			"owner":        owner,
			"ghost":        ghost,
			"content_type": ct,
			"size_bytes":   len(raw),
			"persistent":   persistent,
			"expires_at":   expiresAt.UTC().Format(time.RFC3339),
		})
		return
	}

	id := strings.TrimPrefix(sub, "blobs/")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		b.serveBlobRead(id, identity{}, false, w, r)
	case http.MethodDelete:
		b.blobMu.Lock()
		if bl, ok := b.blobs[id]; ok {
			b.blobBytes -= int64(len(bl.data))
			b.removeDiskBlobLocked(bl)
			delete(b.blobs, id)
		}
		b.blobMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (b *runtimeBridge) serveBlobRead(id string, who identity, enforceScope bool, w http.ResponseWriter, r *http.Request) {
	b.blobMu.Lock()
	bl, ok := b.blobs[id]
	if ok && time.Now().After(bl.expiresAt) {
		b.blobBytes -= int64(len(bl.data))
		b.removeDiskBlobLocked(bl)
		delete(b.blobs, id)
		ok = false
	}
	b.blobMu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if enforceScope {
		if bl.ghost && !isGhostRequest(r) {
			http.NotFound(w, r)
			return
		}
		if bl.owner != "" && !who.admin && who.owner != bl.owner && who.account.Subject != bl.owner {
			http.Error(w, "blob belongs to another owner", http.StatusForbidden)
			return
		}
	}
	var payload []byte
	if bl.diskPath != "" {
		raw, err := os.ReadFile(bl.diskPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		payload = raw
	} else {
		payload = bl.data
	}
	w.Header().Set("Content-Type", bl.contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if bl.ghost {
		w.Header().Set("Cache-Control", "no-store")
	}
	if bl.name != "" {
		disp := "attachment"
		if strings.HasPrefix(bl.contentType, "image/") || strings.HasPrefix(bl.contentType, "audio/") || strings.HasPrefix(bl.contentType, "video/") || bl.contentType == "application/pdf" {
			disp = "inline"
		}
		w.Header().Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": bl.name}))
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(payload)
	}
}

func (b *runtimeBridge) reapExpiredBlobs() {
	now := time.Now()
	b.blobMu.Lock()
	defer b.blobMu.Unlock()
	for id, bl := range b.blobs {
		if now.After(bl.expiresAt) {
			b.blobBytes -= int64(len(bl.data))
			b.removeDiskBlobLocked(bl)
			delete(b.blobs, id)
		}
	}
}

func writeBridgeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
