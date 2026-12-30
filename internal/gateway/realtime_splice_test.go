package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/pkg/audio"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestRealtimeSpliceVoicesTracingBinaryAndShutdown(t *testing.T) {
	h := newHarness(t, func(s *setup) { s.voices = true })

	// Create a saved Nebu /voices profile with a real WAV reference clip.
	wavClip := audio.WriteWAV(audio.Clip{Rate: 24000, Samples: make([]int16, 480)})
	if _, err := h.voices.Create(context.Background(), db.ChatOwner{}, &v1.Voice{
		Name:         "alice",
		Kind:         v1.VoiceKind_VOICE_KIND_CLONED,
		Language:     "en",
		Instructions: "Warm and concise",
		Transcript:   "The quick brown fox.",
		Shared:       true,
	}, wavClip, "", true); err != nil {
		t.Fatalf("voices.Create: %v", err)
	}

	var (
		mu             sync.Mutex
		gotPath        string
		gotSubprotocol string
		gotSessionUpd  map[string]any
		gotBinary      []byte
		closeCh        = make(chan struct{})
	)
	upgrader := websocket.Upgrader{
		Subprotocols: []string{"nebu.omni.v1", "realtime"},
		CheckOrigin:  func(*http.Request) bool { return true },
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		mu.Lock()
		gotPath = r.URL.Path
		gotSubprotocol = conn.Subprotocol()
		mu.Unlock()
		for {
			mt, data, err := conn.ReadMessage()
			if err != nil {
				select {
				case <-closeCh:
				default:
					close(closeCh)
				}
				return
			}
			if mt == websocket.BinaryMessage {
				mu.Lock()
				gotBinary = append([]byte(nil), data...)
				mu.Unlock()
				_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{0x01}, data...))
				continue
			}
			var ev map[string]any
			if json.Unmarshal(data, &ev) == nil && ev["type"] == "session.update" {
				mu.Lock()
				gotSessionUpd = ev
				mu.Unlock()
				_ = conn.WriteJSON(map[string]any{"type": "session.updated"})
			}
		}
	}))
	defer upstream.Close()

	addr, err := datalayer.ParseAddress(strings.TrimPrefix(upstream.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	owner := pools.OwnerRef{Kind: pools.OwnerInstance, ID: "inst-rt"}
	inv := &v1.RuntimeInventory{
		Capabilities: []string{"realtime"},
		Audio: &v1.AudioCapabilities{
			Capabilities: []string{"realtime"},
			Realtime: &v1.RealtimeCapabilities{
				Path:            "/custom/realtime",
				Subprotocols:    []string{"nebu.omni.v1", "realtime"},
				StreamEnvelope:  true,
				VoiceResolution: true,
			},
		},
	}
	ctx := context.Background()
	if err := h.mgr.Publish(ctx, owner, pools.Membership{
		Model:     key("omni"),
		Runtime:   "minicpmo",
		Protocol:  datalayer.AppProtocolHTTP,
		Inventory: inv,
	}, []pools.Published{{InstanceID: "inst-rt", NodeID: testNode, Address: addr, Ready: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.mgr.NameRoute(ctx, owner, "omni-live", pools.RouteSpec{ServedName: "omni"}); err != nil {
		t.Fatal(err)
	}

	c := h.call(t, "?model=omni-live", nil, "nebu.omni.v1", "realtime")
	if c.conn.Subprotocol() != "nebu.omni.v1" {
		t.Fatalf("client subprotocol = %q, want nebu.omni.v1", c.conn.Subprotocol())
	}

	// Send session.update referencing saved voice "alice".
	c.send(map[string]any{
		"type": "session.update",
		"session": map[string]any{
			"audio": map[string]any{
				"output": map[string]any{"voice": "alice"},
			},
		},
	})
	c.until("session.updated")

	// Send a raw binary frame and confirm bidirectional pass-through.
	if err := c.conn.WriteMessage(websocket.BinaryMessage, []byte{0xAA, 0xBB, 0xCC}); err != nil {
		t.Fatal(err)
	}
	mt, echoedBin, err := c.conn.ReadMessage()
	if err != nil || mt != websocket.BinaryMessage || !slices.Equal(echoedBin, []byte{0x01, 0xAA, 0xBB, 0xCC}) {
		t.Fatalf("binary splice echo = (%d, %x, %v)", mt, echoedBin, err)
	}

	mu.Lock()
	path := gotPath
	sub := gotSubprotocol
	upd := gotSessionUpd
	binSeen := gotBinary
	mu.Unlock()

	if path != "/custom/realtime" || sub != "nebu.omni.v1" {
		t.Fatalf("upstream saw path=%q sub=%q", path, sub)
	}
	if !slices.Equal(binSeen, []byte{0xAA, 0xBB, 0xCC}) {
		t.Fatalf("upstream binary = %x", binSeen)
	}

	// Verify Nebu /voices WAV audio + transcript were injected into session.audio.output.reference.
	sess, _ := upd["session"].(map[string]any)
	aud, _ := sess["audio"].(map[string]any)
	out, _ := aud["output"].(map[string]any)
	ref, _ := out["reference"].(map[string]any)
	if ref == nil {
		t.Fatalf("expected audio.output.reference injected into session.update, got: %+v", upd)
	}
	if ref["name"] != "alice" || ref["ref_text"] != "The quick brown fox." || ref["language"] != "en" {
		t.Fatalf("unexpected voice reference metadata: %+v", ref)
	}
	decodedWAV, err := base64.StdEncoding.DecodeString(ref["ref_audio"].(string))
	if err != nil || !slices.Equal(decodedWAV, wavClip) {
		t.Fatalf("decoded ref_audio mismatch (len=%d, want=%d, err=%v)", len(decodedWAV), len(wavClip), err)
	}

	// Graceful gateway shutdown drains spliced sessions with CloseServiceRestart (1012).
	h.g.closeConversations()
	_ = c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, closeErr := c.conn.ReadMessage()
	ce, ok := closeErr.(*websocket.CloseError)
	if !ok || ce.Code != websocket.CloseServiceRestart {
		t.Fatalf("expected CloseServiceRestart (1012) on shutdown, got %T %v", closeErr, closeErr)
	}

	// Verify TRACE_KIND_REALTIME trace was recorded and finished.
	waitFor(t, "spliced realtime trace", func() bool {
		traces, _, _ := h.g.Traces().List(ctx, Viewer{All: true}, TraceFilter{Route: "omni-live"}, 0, 20)
		for _, tr := range traces {
			if tr.GetRoute() == "omni-live" && tr.GetKind() == v1.TraceKind_TRACE_KIND_REALTIME && tr.GetFinishedAt() != nil {
				return true
			}
		}
		return false
	})
}
