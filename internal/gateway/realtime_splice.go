package gateway

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/telemetry"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type splicedSession struct {
	id   string
	down *websocket.Conn
	up   *websocket.Conn
	once sync.Once
}

func (s *splicedSession) drainClose() {
	s.once.Do(func() {
		msg := websocket.FormatCloseMessage(websocket.CloseServiceRestart, "the gateway is stopping")
		_ = s.down.WriteControl(websocket.CloseMessage, msg, time.Now().Add(time.Second))
		_ = s.up.WriteControl(websocket.CloseMessage, msg, time.Now().Add(time.Second))
		_ = s.down.Close()
		_ = s.up.Close()
	})
}

// Joins a client's socket to the realtime path of a runtime that holds spoken conversations itself,
// waking idle slots, negotiating subprotocols, resolving Nebu /voices on session.update, tracking
// graceful shutdown, and recording a TRACE_KIND_REALTIME trace.
func (g *Gateway) splice(w http.ResponseWriter, r *http.Request, rt *v1.Route) {
	client := chat.ClientOf(v1.ApiFlavor_API_FLAVOR_OPENAI)

	// Resolve through the gateway resolver first so idle/sleeping slots wake automatically.
	var ep datalayer.Endpoint
	if pool, _, err := g.resolver.Resolve(r.Context(), rt.GetName()); err == nil {
		if ready := g.store.Endpoints(pool.ID, datalayer.ReadyAndHealthy); len(ready) > 0 {
			ep = ready[0]
		} else if all := g.store.Endpoints(pool.ID, nil); len(all) > 0 {
			for _, cand := range all {
				if cand.Ready() {
					ep = cand
					break
				}
			}
		}
	} else if pool, ok := g.routePool(rt); ok {
		if ready := g.store.Endpoints(pool.ID, datalayer.ReadyAndHealthy); len(ready) > 0 {
			ep = ready[0]
		}
	}

	var hostAddr, instanceID string
	if ep != nil {
		hostAddr = ep.Address().String()
		instanceID = ep.Labels()[datalayer.LabelInstance]
	} else if uStr, instID, _, ok := g.CustomTargetEndpoint(rt.GetName(), ""); ok {
		if u, perr := url.Parse(uStr); perr == nil {
			hostAddr = u.Host
			instanceID = instID
		}
	}
	if hostAddr == "" {
		w.Header().Set("Retry-After", "2")
		client.Error(w, chat.Failure{Status: http.StatusServiceUnavailable, Code: chat.CodeModelUnavailable, Message: "model " + rt.GetName() + " has no ready endpoint, retry shortly"})
		return
	}

	rtCaps := rt.GetStatus().GetInventory().GetAudio().GetRealtime()
	upPath := cmp.Or(strings.TrimSpace(rtCaps.GetPath()), realtimePath)
	if !strings.HasPrefix(upPath, "/") {
		upPath = "/" + upPath
	}

	allowedSubs := rtCaps.GetSubprotocols()
	if len(allowedSubs) == 0 {
		allowedSubs = []string{realtimeProtocol}
	}
	var offeredSubs []string
	for _, p := range websocket.Subprotocols(r) {
		if strings.HasPrefix(p, keyProtocol) {
			continue
		}
		if slices.Contains(allowedSubs, p) {
			offeredSubs = append(offeredSubs, p)
		}
	}
	if len(offeredSubs) == 0 {
		offeredSubs = allowedSubs
	}

	q := r.URL.Query()
	q.Del("ghost")
	q.Set("model", servedName(rt))
	target := url.URL{Scheme: "ws", Host: hostAddr, Path: upPath, RawQuery: q.Encode()}
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second, Subprotocols: offeredSubs, NetDialContext: g.dial}
	up, resp, err := dialer.DialContext(r.Context(), target.String(), nil)
	if err != nil {
		status := http.StatusBadGateway
		if resp != nil {
			status = resp.StatusCode
		}
		client.Error(w, chat.Failure{Status: status, Code: chat.CodeUpstream, Message: "model " + rt.GetName() + " did not open a conversation: " + err.Error()})
		return
	}
	defer up.Close()
	up.SetReadLimit(realtimeMaxEvent)

	var upgraderSubs []string
	if negotiated := up.Subprotocol(); negotiated != "" {
		upgraderSubs = []string{negotiated}
	} else {
		upgraderSubs = allowedSubs
	}
	upgrader := websocket.Upgrader{Subprotocols: upgraderSubs, CheckOrigin: func(r *http.Request) bool { return g.socketOrigin(r) }}
	down, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer down.Close()
	down.SetReadLimit(realtimeMaxEvent)

	if instanceID != "" {
		g.dispatchCount(instanceID).Add(1)
		inflight := g.instanceCount(instanceID)
		inflight.Add(1)
		defer inflight.Add(-1)
	}

	who := identityOf(r)
	ghost := isGhostRequest(r) || telemetry.IsGhost(r.Context())
	opened := g.clock.Now()
	sessID := "splice_" + db.NewID()

	sess := &splicedSession{id: sessID, down: down, up: up}
	g.conversations.Store(sessID, sess)
	defer g.conversations.Delete(sessID)

	var (
		tr   *v1.Trace
		slot uint64
	)
	if !ghost && g.traces != nil {
		tr = &v1.Trace{
			Id:        db.NewID(),
			ClientApi: v1.ApiFlavor_API_FLAVOR_OPENAI,
			Path:      realtimePath,
			Kind:      v1.TraceKind_TRACE_KIND_REALTIME,
			Stream:    true,
			Route:     rt.GetName(),
			Endpoint:  hostAddr,
			StartedAt: timestamppb.New(opened),
			Remote:    r.RemoteAddr,
			RequestId: sessID,
		}
		slot = g.traces.start(tr, who.owner)
	}
	if !ghost {
		g.log.Info("spoken conversation joined to its runtime", "session", sessID, "model", rt.GetName(), "endpoint", hostAddr, "path", upPath, "subprotocol", up.Subprotocol())
	}

	resolveVoices := g.voices != nil && (rtCaps == nil || rtCaps.GetVoiceResolution())
	var framesIn, framesOut, bytesIn, bytesOut atomic.Int64
	var closeReason atomic.Pointer[string]
	setReason := func(reason string) {
		closeReason.CompareAndSwap(nil, &reason)
	}

	var wg sync.WaitGroup
	pipe := func(from, to *websocket.Conn, inbound bool) {
		defer wg.Done()
		for {
			kind, data, err := from.ReadMessage()
			if err != nil {
				code, text := websocket.CloseNormalClosure, ""
				if ce, ok := err.(*websocket.CloseError); ok && ce.Code != websocket.CloseNoStatusReceived {
					code, text = ce.Code, ce.Text
				}
				if inbound {
					setReason("client closed")
				} else {
					setReason("upstream closed")
				}
				_ = to.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, text), time.Now().Add(time.Second))
				_ = to.Close()
				return
			}
			if inbound {
				framesIn.Add(1)
				bytesIn.Add(int64(len(data)))
				if resolveVoices && kind == websocket.TextMessage && len(data) > 0 {
					vctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
					data = g.enrichSpliceVoiceUpdate(vctx, who, data)
					cancel()
				}
			} else {
				framesOut.Add(1)
				bytesOut.Add(int64(len(data)))
			}
			_ = to.SetWriteDeadline(time.Now().Add(realtimeWrite))
			if to.WriteMessage(kind, data) != nil {
				_ = from.Close()
				return
			}
		}
	}
	wg.Add(2)
	go pipe(down, up, true)
	go pipe(up, down, false)
	wg.Wait()

	if tr != nil {
		why := "closed"
		if p := closeReason.Load(); p != nil {
			why = *p
		}
		summary, _ := json.Marshal(map[string]any{
			"spliced":     true,
			"endpoint":    hostAddr,
			"subprotocol": up.Subprotocol(),
			"frames_in":   framesIn.Load(),
			"frames_out":  framesOut.Load(),
			"bytes_in":    bytesIn.Load(),
			"bytes_out":   bytesOut.Load(),
			"seconds":     g.clock.Now().Sub(opened).Seconds(),
			"ended":       why,
		})
		tr.Response, tr.Status, tr.Stop = string(summary), http.StatusSwitchingProtocols, "stop"
		g.traces.finish(tr, who.owner, slot)
	}
}

// enrichSpliceVoiceUpdate checks an OpenAI Realtime session.update frame for a saved Nebu voice
// name and attaches an additive audio.output.reference object (with base64 WAV ref_audio,
// ref_text, instructions, and language) so native realtime runtimes inherit Nebu's /voices library.
func (g *Gateway) enrichSpliceVoiceUpdate(ctx context.Context, who identity, raw []byte) []byte {
	if !strings.Contains(string(raw), `"session.update"`) {
		return raw
	}
	var env map[string]any
	if json.Unmarshal(raw, &env) != nil {
		return raw
	}
	if typ, _ := env["type"].(string); typ != "session.update" {
		return raw
	}
	sess, ok := env["session"].(map[string]any)
	if !ok {
		return raw
	}
	var voiceName string
	var audioOut map[string]any
	if audioObj, ok := sess["audio"].(map[string]any); ok {
		if outObj, ok := audioObj["output"].(map[string]any); ok {
			audioOut = outObj
			voiceName, _ = outObj["voice"].(string)
		}
	}
	if voiceName == "" {
		voiceName, _ = sess["voice"].(string)
	}
	voiceName = strings.TrimSpace(voiceName)
	if voiceName == "" {
		return raw
	}
	resolved, err := g.voices.Resolve(ctx, who.account, voiceName)
	if err != nil || resolved == nil || resolved.Voice == nil {
		return raw
	}
	v := resolved.Voice
	ref := map[string]any{
		"voice_id":     v.GetId(),
		"name":         v.GetName(),
		"kind":         strings.ToLower(strings.TrimPrefix(v.GetKind().String(), "VOICE_KIND_")),
		"preset":       v.GetPreset(),
		"language":     v.GetLanguage(),
		"instructions": v.GetInstructions(),
		"ref_text":     v.GetTranscript(),
		"speed":        v.GetSpeed(),
	}
	if len(resolved.Clip) > 0 {
		ref["ref_audio"] = base64.StdEncoding.EncodeToString(resolved.Clip)
		ref["ref_audio_media_type"] = "audio/wav"
	}
	if audioOut == nil {
		audioObj, ok := sess["audio"].(map[string]any)
		if !ok {
			audioObj = map[string]any{}
			sess["audio"] = audioObj
		}
		audioOut = map[string]any{}
		audioObj["output"] = audioOut
	}
	audioOut["reference"] = ref
	if v.GetPreset() != "" {
		audioOut["voice"] = v.GetPreset()
	}
	enriched, err := json.Marshal(env)
	if err != nil {
		return raw
	}
	return enriched
}
