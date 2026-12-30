package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestGenericRouteProxyHTTPAndSSE(t *testing.T) {
	h := newHarness(t, func(s *setup) { s.keys = []string{"gw-secret-key"} })

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/echo":
			w.Header().Set("Content-Type", "application/json")
			body, _ := io.ReadAll(r.Body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"method":   r.Method,
				"path":     r.URL.Path,
				"query":    r.URL.RawQuery,
				"prefix":   r.Header.Get("X-Forwarded-Prefix"),
				"auth":     r.Header.Get("Authorization"),
				"body":     string(body),
			})
		case "/events":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			for i := 1; i <= 2; i++ {
				_, _ = fmt.Fprintf(w, "data: tick-%d\n\n", i)
				flusher.Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	h.publish("alpha", "alpha-model", "custom", datalayer.AppProtocolHTTP, true, pools.RouteSpec{}, up.URL)

	// Unauthenticated request rejected with 401.
	unauth := h.do(http.MethodGet, "/v1/routes/alpha/echo", "")
	if unauth.status != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauth.status)
	}

	// Authenticated PUT strips Authorization, strips prefix, sets X-Forwarded-Prefix.
	r := h.do(http.MethodPut, "/v1/routes/alpha/echo?x=1", `{"hello":"world"}`, "Authorization", "Bearer gw-secret-key")
	if r.status != http.StatusOK {
		t.Fatalf("PUT status = %d: %s", r.status, r.body)
	}
	doc := r.json(t)
	if doc["method"] != "PUT" || doc["path"] != "/echo" || doc["query"] != "x=1" {
		t.Fatalf("echo mismatch: %+v", doc)
	}
	if doc["prefix"] != "/v1/routes/alpha" {
		t.Fatalf("X-Forwarded-Prefix = %q, want /v1/routes/alpha", doc["prefix"])
	}
	if doc["auth"] != "" {
		t.Fatalf("Authorization header was not stripped: %q", doc["auth"])
	}

	// SSE streams cleanly.
	sseResp := h.do(http.MethodGet, "/v1/routes/alpha/events", "", "Authorization", "Bearer gw-secret-key")
	if sseResp.status != http.StatusOK || !strings.Contains(string(sseResp.body), "data: tick-1") || !strings.Contains(string(sseResp.body), "data: tick-2") {
		t.Fatalf("SSE response (%d): %s", sseResp.status, sseResp.body)
	}

	// Trace recorded with TRACE_KIND_OTHER.
	traceID := r.header.Get(TraceHeader)
	waitFor(t, "route proxy trace", func() bool {
		tr, ok, _ := h.g.Traces().Get(context.Background(), Viewer{All: true}, traceID)
		return ok && tr.GetFinishedAt() != nil
	})
	tr, _, _ := h.g.Traces().Get(context.Background(), Viewer{All: true}, traceID)
	if tr.GetKind() != v1.TraceKind_TRACE_KIND_OTHER || tr.GetRoute() != "alpha" {
		t.Fatalf("trace kind=%v route=%q", tr.GetKind(), tr.GetRoute())
	}
}

func TestGenericRouteProxyWebSocketMultiPortAndIsolation(t *testing.T) {
	h := newHarness(t)

	wsEcho := func(tag string) *httptest.Server {
		upgrader := websocket.Upgrader{
			Subprotocols: []string{"nebu.stream.v1", "custom.proto"},
			CheckOrigin:  func(*http.Request) bool { return true },
		}
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if websocket.IsWebSocketUpgrade(r) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				for {
					mt, msg, err := conn.ReadMessage()
					if err != nil {
						return
					}
					if mt == websocket.TextMessage {
						_ = conn.WriteMessage(websocket.TextMessage, []byte(tag+":"+conn.Subprotocol()+":"+string(msg)))
					} else {
						_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte(tag+":"), msg...))
					}
				}
			}
			_, _ = io.WriteString(w, tag+":"+r.URL.Path)
		}))
	}

	srvA := wsEcho("slotA")
	defer srvA.Close()
	srvB := wsEcho("slotB")
	defer srvB.Close()
	srvAux := wsEcho("auxPort")
	defer srvAux.Close()

	// Two slots running the same custom runtime with zero path collision + a named secondary port on slotA.
	uA, _ := url.Parse(srvA.URL)
	pA, _ := strconv.Atoi(uA.Port())
	uAux, _ := url.Parse(srvAux.URL)
	pAux, _ := strconv.Atoi(uAux.Port())

	spec := &v1.CustomRuntimeSpec{
		Id: "shared-rt",
		Ports: []*v1.CustomPort{
			{Name: "http", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP},
			{Name: "aux", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP},
		},
	}
	if _, err := h.g.RegisterCustom(context.Background(), &v1.Instance{Id: "inst-a", Name: "slot-a", RuntimeId: "shared-rt"}, spec, map[string]int{"http": pA, "aux": pAux}); err != nil {
		t.Fatalf("RegisterCustom slot-a: %v", err)
	}
	h.publish("slot-b", "shared-b", "shared-rt", datalayer.AppProtocolHTTP, true, pools.RouteSpec{}, srvB.URL)

	// HTTP requests reach each slot and named port without collision.
	if r := h.do(http.MethodGet, "/v1/routes/slot-a/ping", ""); r.status != http.StatusOK || string(r.body) != "slotA:/ping" {
		t.Fatalf("slot-a = (%d) %q", r.status, r.body)
	}
	if r := h.do(http.MethodGet, "/v1/routes/slot-b/ping", ""); r.status != http.StatusOK || string(r.body) != "slotB:/ping" {
		t.Fatalf("slot-b = (%d) %q", r.status, r.body)
	}
	if r := h.do(http.MethodGet, "/v1/routes/slot-a/ports/aux/status", ""); r.status != http.StatusOK || string(r.body) != "auxPort:/status" {
		t.Fatalf("slot-a aux port = (%d) %q", r.status, r.body)
	}

	// WebSocket carries negotiated subprotocol + both text and binary frames.
	wsURL := "ws" + strings.TrimPrefix(h.srv.URL, "http") + "/v1/routes/slot-a/stream"
	dialer := websocket.Dialer{Subprotocols: []string{"nebu.stream.v1"}}
	conn, _, err := dialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("WS dial: %v", err)
	}
	defer conn.Close()
	if conn.Subprotocol() != "nebu.stream.v1" {
		t.Fatalf("negotiated subprotocol = %q, want nebu.stream.v1", conn.Subprotocol())
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	mt, data, err := conn.ReadMessage()
	if err != nil || mt != websocket.TextMessage || string(data) != "slotA:nebu.stream.v1:hello" {
		t.Fatalf("text echo = (%d, %q, %v)", mt, string(data), err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte{0xDE, 0xAD, 0xBE, 0xEF}); err != nil {
		t.Fatal(err)
	}
	mt, bin, err := conn.ReadMessage()
	if err != nil || mt != websocket.BinaryMessage || string(bin[:6]) != "slotA:" || !slices.Equal(bin[6:], []byte{0xDE, 0xAD, 0xBE, 0xEF}) {
		t.Fatalf("binary echo = (%d, %x, %v)", mt, bin, err)
	}
}

func TestModelsEndpointExposesDiscoveryMetadata(t *testing.T) {
	h := newHarness(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer up.Close()

	addr, err := datalayer.ParseAddress(strings.TrimPrefix(up.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	owner := pools.OwnerRef{Kind: pools.OwnerInstance, ID: "inst-omni"}
	inv := &v1.RuntimeInventory{
		ContextLength:    32768,
		Capabilities:     []string{"completion", "realtime", "vision"},
		Modalities:       []string{"text", "audio", "image", "video"},
		InputModalities:  []string{"text", "audio", "image", "video"},
		OutputModalities: []string{"text", "audio"},
		Protocols: []*v1.ProtocolEndpoint{
			{Id: "openai.realtime", Transport: "websocket", Port: "http", Path: "/v1/realtime", Subprotocols: []string{"realtime"}},
		},
		Audio: &v1.AudioCapabilities{
			Capabilities: []string{"realtime"},
			Realtime: &v1.RealtimeCapabilities{
				Path:            "/v1/realtime",
				Subprotocols:    []string{"realtime"},
				StreamEnvelope:  true,
				VoiceResolution: true,
				InputChannels:   []string{"audio", "camera", "screen"},
				OutputChannels:  []string{"audio", "text"},
				TextToggle:      true,
				StreamingTools:  true,
			},
		},
		Custom: &v1.CustomInventory{
			Surfaces: []*v1.CustomSurface{
				{Id: "hud", Label: "HUD", Kind: "tab", Port: "http", Path: "/hud"},
			},
		},
	}
	ctx := context.Background()
	if err := h.mgr.Publish(ctx, owner, pools.Membership{
		Model:     key("minicpmo"),
		Runtime:   "minicpmo",
		Protocol:  datalayer.AppProtocolHTTP,
		Inventory: inv,
	}, []pools.Published{{InstanceID: "inst-omni", NodeID: testNode, Address: addr, Ready: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.mgr.NameRoute(ctx, owner, "omni", pools.RouteSpec{ServedName: "minicpmo"}); err != nil {
		t.Fatal(err)
	}

	r := h.do(http.MethodGet, "/v1/models/omni", "")
	if r.status != http.StatusOK {
		t.Fatalf("/v1/models/omni status = %d: %s", r.status, r.body)
	}
	doc := r.json(t)
	if doc["route_base"] != "/v1/routes/omni" {
		t.Fatalf("route_base = %v, want /v1/routes/omni", doc["route_base"])
	}
	caps, _ := doc["capabilities"].([]any)
	var capStrs []string
	for _, c := range caps {
		if s, ok := c.(string); ok {
			capStrs = append(capStrs, s)
		}
	}
	for _, want := range []string{"realtime", "vision"} {
		if !slices.Contains(capStrs, want) {
			t.Fatalf("capabilities = %v, missing %q", capStrs, want)
		}
	}
	if protos, _ := doc["protocols"].([]any); len(protos) != 1 {
		t.Fatalf("protocols = %v", doc["protocols"])
	}
	if surfs, _ := doc["surfaces"].([]any); len(surfs) != 1 {
		t.Fatalf("surfaces = %v", doc["surfaces"])
	}
	invDoc, _ := doc["inventory"].(map[string]any)
	rtDoc, _ := invDoc["realtime"].(map[string]any)
	if rtDoc == nil || rtDoc["stream_envelope"] != true || rtDoc["path"] != "/v1/realtime" {
		t.Fatalf("inventory.realtime = %v", rtDoc)
	}
	_ = time.Second
}

func TestGenericRouteProxyPolicyRateAndInFlight(t *testing.T) {
	h := newHarness(t)
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer func() {
		close(release)
		slow.Close()
	}()

	h.publish("rated", "m-rated", "custom", datalayer.AppProtocolHTTP, true, pools.RouteSpec{
		Policy: &v1.Policy{RequestsPerSecond: 0.5, Burst: 1},
	}, slow.URL)
	h.publish("capped", "m-capped", "custom", datalayer.AppProtocolHTTP, true, pools.RouteSpec{
		Policy: &v1.Policy{MaxInFlight: 1},
	}, slow.URL)

	// Rate limit admits burst=1 then sheds with 429 + Retry-After.
	if r := h.do(http.MethodGet, "/v1/routes/rated/ping", ""); r.status != http.StatusOK {
		t.Fatalf("first rated = %d", r.status)
	}
	if r := h.do(http.MethodGet, "/v1/routes/rated/ping", ""); r.status != http.StatusTooManyRequests || r.header.Get("Retry-After") == "" {
		t.Fatalf("second rated = (%d, Retry-After=%q), want 429", r.status, r.header.Get("Retry-After"))
	}

	// MaxInFlight=1 holds first request and sheds second concurrent request with 429.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = h.do(http.MethodGet, "/v1/routes/capped/slow", "")
	}()
	waitFor(t, "capped inflight", func() bool { return h.g.routeState("capped").inflight.Load() == 1 })
	if r := h.do(http.MethodGet, "/v1/routes/capped/ping", ""); r.status != http.StatusTooManyRequests {
		t.Fatalf("over MaxInFlight = %d, want 429", r.status)
	}
	close(release)
	release = make(chan struct{})
	wg.Wait()
	waitFor(t, "capped released", func() bool { return h.g.routeState("capped").inflight.Load() == 0 })
	if r := h.do(http.MethodGet, "/v1/routes/capped/ping", ""); r.status != http.StatusOK {
		t.Fatalf("after release = %d, want 200", r.status)
	}
}

type fakeWSPeers struct {
	self   string
	target string
	token  string
}

func (p *fakeWSPeers) Self() string { return p.self }
func (p *fakeWSPeers) Dial(_ context.Context, _ string) (string, *http.Client, error) {
	return p.target, http.DefaultClient, nil
}
func (p *fakeWSPeers) DialWebSocket(_ context.Context, _ string) (string, http.Header, *tls.Config, error) {
	return p.target, http.Header{"Authorization": {"Bearer " + p.token}}, nil, nil
}
func (p *fakeWSPeers) MoveSlotTo(context.Context, string, string, string, string) error { return nil }
func (p *fakeWSPeers) DropSlotOn(context.Context, string, string, string) error         { return nil }

func TestGenericRouteProxyMeshForwardedWebSocket(t *testing.T) {
	var (
		mu       sync.Mutex
		gotAuth  string
		gotEntry string
		gotPath  string
	)
	upgrader := websocket.Upgrader{
		Subprotocols: []string{"nebu.mesh.v1"},
		CheckOrigin:  func(*http.Request) bool { return true },
	}
	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotEntry = r.Header.Get(EntryHeader)
		gotPath = r.URL.Path
		mu.Unlock()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			mt, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			_ = conn.WriteMessage(mt, append([]byte("peer:"), msg...))
		}
	}))
	defer peerSrv.Close()

	h := newHarness(t, func(s *setup) {
		s.peers = &fakeWSPeers{self: testNode, target: peerSrv.URL, token: "mesh-session-tok"}
	})
	h.publish("remote-ws", "m-remote", "custom", datalayer.AppProtocolHTTP, true, pools.RouteSpec{NodeID: "n2"}, "127.0.0.1:1")

	dialer := websocket.Dialer{Subprotocols: []string{"nebu.mesh.v1"}}
	conn, _, err := dialer.Dial("ws"+strings.TrimPrefix(h.srv.URL, "http")+"/v1/routes/remote-ws/live", nil)
	if err != nil {
		t.Fatalf("mesh WS dial: %v", err)
	}
	defer conn.Close()
	if conn.Subprotocol() != "nebu.mesh.v1" {
		t.Fatalf("subprotocol = %q, want nebu.mesh.v1", conn.Subprotocol())
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if mt, msg, err := conn.ReadMessage(); err != nil || mt != websocket.TextMessage || string(msg) != "peer:hello" {
		t.Fatalf("mesh WS text = (%d, %q, %v)", mt, string(msg), err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte{0x01, 0x02}); err != nil {
		t.Fatal(err)
	}
	if mt, bin, err := conn.ReadMessage(); err != nil || mt != websocket.BinaryMessage || !slices.Equal(bin, []byte{'p', 'e', 'e', 'r', ':', 0x01, 0x02}) {
		t.Fatalf("mesh WS binary = (%d, %x, %v)", mt, bin, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "Bearer mesh-session-tok" || gotEntry != testNode || gotPath != "/v1/routes/remote-ws/live" {
		t.Fatalf("peer saw auth=%q entry=%q path=%q", gotAuth, gotEntry, gotPath)
	}
}
