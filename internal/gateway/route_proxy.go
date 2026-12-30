package gateway

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/mesh"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/requestcontrol"
	"github.com/lotekrelay/nebu/pkg/telemetry"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const routesProxyPrefix = "/v1/routes/"

// parseRouteProxyPath splits /v1/routes/{route}[/ports/{port}][/{rest...}] into
// route name, optional named port, stripped upstream path, and the matched prefix.
func parseRouteProxyPath(rawPath string) (routeName, portName, upstreamPath, prefix string, ok bool) {
	rest, matched := strings.CutPrefix(rawPath, routesProxyPrefix)
	if !matched || rest == "" {
		return "", "", "", "", false
	}
	seg, tail, hasTail := strings.Cut(rest, "/")
	if seg == "" {
		return "", "", "", "", false
	}
	decodedRoute, err := url.PathUnescape(seg)
	if err != nil || strings.TrimSpace(decodedRoute) == "" {
		return "", "", "", "", false
	}
	routeName = decodedRoute
	prefix = routesProxyPrefix + seg
	if !hasTail || tail == "" {
		return routeName, "", "/", prefix, true
	}
	if afterPorts, isPorts := strings.CutPrefix(tail, "ports/"); isPorts {
		pSeg, pTail, hasPTail := strings.Cut(afterPorts, "/")
		if pSeg != "" {
			if decPort, perr := url.PathUnescape(pSeg); perr == nil && strings.TrimSpace(decPort) != "" {
				portName = strings.TrimSpace(decPort)
				prefix = prefix + "/ports/" + pSeg
				if !hasPTail || pTail == "" {
					return routeName, portName, "/", prefix, true
				}
				return routeName, portName, "/" + pTail, prefix, true
			}
		}
	}
	return routeName, "", "/" + tail, prefix, true
}

// serveRouteProxy is Nebu's generic, protocol-agnostic proxy mounted at /v1/routes/{route}/...
// and /v1/routes/{route}/ports/{port}/..., supporting full-duplex HTTP/1.1, SSE, chunked streaming,
// h2c/gRPC, and arbitrary text+binary WebSockets (local and mesh-forwarded) with subprotocol
// negotiation, route policies, weighted canary resolution, and gateway tracing.
func (g *Gateway) serveRouteProxy(w http.ResponseWriter, r *http.Request) {
	routeName, portName, upstreamPath, prefix, ok := parseRouteProxyPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}

	ctx := r.Context()
	who := identityOf(r)
	ghost := isGhostRequest(r) || telemetry.IsGhost(ctx)
	if ghost {
		ctx = telemetry.WithGhost(ctx)
	}
	reqID := cmp.Or(strings.TrimSpace(r.Header.Get(requestcontrol.HeaderRequestID)), newRequestID())
	started := g.clock.Now()
	isWS := websocket.IsWebSocketUpgrade(r)

	rv, hasRoute := g.pools.RouteView(routeName)
	pol := effectivePolicy(rv.GetSpec().GetPolicy(), g.policy())

	// Enforce route policy (rate limit, max_in_flight, request timeout) for local entry requests.
	st := g.routeState(routeName)
	if !ghost {
		st.requests.Add(1)
	}
	if rate := pol.GetRequestsPerSecond(); rate > 0 {
		burst := int(pol.GetBurst())
		if burst == 0 {
			burst = int(math.Ceil(rate))
		}
		if admitted, wait := st.take(g.clock.Now(), rate, max(burst, 1)); !admitted {
			secs := max(1, int(math.Ceil(wait.Seconds())))
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			chat.ClientOf(v1.ApiFlavor_API_FLAVOR_OPENAI).Error(w, chat.Failure{
				Status:  http.StatusTooManyRequests,
				Code:    chat.CodeRateLimit,
				Message: fmt.Sprintf("route %s is over its %g requests per second, retry shortly", routeName, rate),
			})
			return
		}
	}
	if maxIF := int64(pol.GetMaxInFlight()); maxIF > 0 {
		cur := st.inflight.Add(1)
		if cur > maxIF {
			st.inflight.Add(-1)
			wait := max(1, int(math.Ceil(g.cfg.Retry.Shed.Seconds())))
			w.Header().Set("Retry-After", strconv.Itoa(wait))
			chat.ClientOf(v1.ApiFlavor_API_FLAVOR_OPENAI).Error(w, chat.Failure{
				Status:  http.StatusTooManyRequests,
				Code:    chat.CodeRateLimit,
				Message: fmt.Sprintf("route %s is at its limit of %d concurrent requests, retry shortly", routeName, maxIF),
			})
			return
		}
	} else {
		st.inflight.Add(1)
	}
	defer st.inflight.Add(-1)

	if !isWS {
		if d := pol.GetRequestTimeoutMs(); d > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Duration(d)*time.Millisecond)
			defer cancel()
		}
	}

	// Check if route is hosted on another mesh node and forward across the mesh (both HTTP and WebSocket).
	if hasRoute && rv.GetNodeId() != "" && g.peers != nil && rv.GetNodeId() != g.peers.Self() {
		g.forwardRouteProxy(ctx, w, r, rv.GetNodeId(), routeName, who, reqID, ghost, started)
		return
	}

	targetURL, instanceID, appProto, err := g.resolveGenericTarget(ctx, routeName, portName)
	if err != nil {
		status := http.StatusNotFound
		code := chat.CodeModelNotFound
		if errors.Is(err, errRouteUnavailable) {
			status = http.StatusServiceUnavailable
			code = chat.CodeModelUnavailable
			w.Header().Set("Retry-After", "2")
		}
		chat.ClientOf(v1.ApiFlavor_API_FLAVOR_OPENAI).Error(w, chat.Failure{Status: status, Code: code, Message: err.Error()})
		return
	}

	if instanceID != "" {
		g.dispatchCount(instanceID).Add(1)
		inflight := g.instanceCount(instanceID)
		inflight.Add(1)
		defer inflight.Add(-1)
	}

	var (
		tr   *v1.Trace
		slot uint64
	)
	if !ghost && g.traces != nil {
		tr = &v1.Trace{
			Id:        db.NewID(),
			ClientApi: v1.ApiFlavor_API_FLAVOR_OPAQUE,
			Path:      r.URL.Path,
			Kind:      v1.TraceKind_TRACE_KIND_OTHER,
			Route:     routeName,
			Endpoint:  targetURL.Host,
			StartedAt: timestamppb.New(started),
			Remote:    r.RemoteAddr,
			RequestId: reqID,
		}
		slot = g.traces.start(tr, who.owner)
	}

	if isWS {
		status, detail := g.proxyRouteWebSocket(ctx, w, r, targetURL, upstreamPath, prefix, instanceID, nil, nil)
		if tr != nil {
			tr.Status = uint32(status)
			tr.Stop = detail
			g.traces.finish(tr, who.owner, slot)
		}
		return
	}

	statusRecorder := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
	if tr != nil {
		statusRecorder.Header().Set(TraceHeader, tr.GetId())
	}
	statusRecorder.Header().Set(requestcontrol.HeaderRequestID, reqID)

	upTimeout := time.Duration(pol.GetUpstreamTimeoutMs()) * time.Millisecond
	rp := &httputil.ReverseProxy{
		Transport:     g.transport(appProto, upTimeout, idleUncapped),
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.SetXForwarded()
			pr.Out.URL.Path = upstreamPath
			pr.Out.URL.RawPath = ""
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-Api-Key")
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Set("X-Forwarded-Prefix", prefix)
			if instanceID != "" {
				pr.Out.Header.Set("X-Nebu-Instance", instanceID)
			}
			pr.Out.Header.Set(requestcontrol.HeaderRequestID, reqID)
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, perr error) {
			if errors.Is(perr, context.Canceled) {
				return
			}
			status := http.StatusBadGateway
			if errors.Is(perr, context.DeadlineExceeded) {
				status = http.StatusGatewayTimeout
			}
			http.Error(rw, fmt.Sprintf("route %s upstream error: %v", routeName, perr), status)
		},
	}

	_ = http.NewResponseController(w).EnableFullDuplex()
	rp.ServeHTTP(statusRecorder, r.WithContext(ctx))

	if tr != nil {
		tr.Status = uint32(statusRecorder.status)
		g.traces.finish(tr, who.owner, slot)
	}
}

var errRouteUnavailable = errors.New("route unavailable")

// resolveGenericTarget resolves a local HTTP(S)/h2c upstream base URL for routeName (and optional portName),
// honoring weighted canary/pool resolution, waking idle slots through g.resolver, and picking the least-loaded ready endpoint.
func (g *Gateway) resolveGenericTarget(ctx context.Context, routeName, portName string) (*url.URL, string, datalayer.AppProtocol, error) {
	// Explicit named port targets the custom multi-port registry directly.
	if portName != "" {
		if uStr, instID, proto, ok := g.CustomTargetEndpoint(routeName, portName); ok {
			return parseCustomEndpoint(uStr, instID, proto)
		}
	}

	// Attempt pool resolution first so weighted canary splits, multi-endpoint load balancing, and idle-slot wake run consistently.
	if pool, _, err := g.resolver.Resolve(ctx, routeName); err == nil {
		if portName != "" {
			if uStr, instID, proto, ok := g.CustomTargetEndpoint(routeName, portName); ok {
				return parseCustomEndpoint(uStr, instID, proto)
			}
			return nil, "", datalayer.AppProtocolHTTP, fmt.Errorf("route %q has no exposed port %q", routeName, portName)
		}
		ep := g.pickLeastLoadedEndpoint(pool.ID)
		if ep != nil {
			u := &url.URL{Scheme: "http", Host: ep.Address().String()}
			return u, ep.Labels()[datalayer.LabelInstance], pool.AppProtocol, nil
		}
	}

	// Fall back to direct custom target registry for standalone custom exposures without a pool.
	if uStr, instID, proto, ok := g.CustomTargetEndpoint(routeName, portName); ok {
		return parseCustomEndpoint(uStr, instID, proto)
	}
	if portName != "" {
		return nil, "", datalayer.AppProtocolHTTP, fmt.Errorf("route %q has no exposed port %q", routeName, portName)
	}
	if rv, ok := g.pools.RouteView(routeName); ok && rv != nil {
		return nil, "", datalayer.AppProtocolHTTP, fmt.Errorf("%w: route %q has no ready endpoints", errRouteUnavailable, routeName)
	}
	return nil, "", datalayer.AppProtocolHTTP, fmt.Errorf("route %q not found", routeName)
}

func parseCustomEndpoint(uStr, instID string, proto v1.CustomPortProtocol) (*url.URL, string, datalayer.AppProtocol, error) {
	u, err := url.Parse(uStr)
	if err != nil {
		return nil, "", datalayer.AppProtocolHTTP, err
	}
	appProto := datalayer.AppProtocolHTTP
	if proto == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_H2C || proto == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_GRPC {
		appProto = datalayer.AppProtocolH2C
	}
	return u, instID, appProto, nil
}

func (g *Gateway) pickLeastLoadedEndpoint(poolID datalayer.PoolID) datalayer.Endpoint {
	candidates := g.store.Endpoints(poolID, datalayer.ReadyAndHealthy)
	if len(candidates) == 0 {
		for _, ep := range g.store.Endpoints(poolID, nil) {
			if ep.Ready() {
				candidates = append(candidates, ep)
			}
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	best := candidates[0]
	bestLoad := int64(math.MaxInt64)
	if id := best.Labels()[datalayer.LabelInstance]; id != "" {
		bestLoad = g.instanceCount(id).Load()
	} else {
		bestLoad = 0
	}
	for _, ep := range candidates[1:] {
		var load int64
		if id := ep.Labels()[datalayer.LabelInstance]; id != "" {
			load = g.instanceCount(id).Load()
		}
		if load < bestLoad {
			best = ep
			bestLoad = load
		}
	}
	return best
}

// proxyRouteWebSocket relays arbitrary text and binary WebSocket frames and negotiated subprotocols.
func (g *Gateway) proxyRouteWebSocket(ctx context.Context, w http.ResponseWriter, r *http.Request, target *url.URL, upstreamPath, prefix, instanceID string, extraHdr http.Header, tlsCfg *tls.Config) (int, string) {
	if !g.socketOrigin(r) {
		http.Error(w, "websocket origin not allowed", http.StatusForbidden)
		return http.StatusForbidden, "origin"
	}

	// Forward client subprotocols except internal auth token carriers.
	var subs []string
	for _, p := range websocket.Subprotocols(r) {
		if strings.HasPrefix(p, keyProtocol) {
			continue
		}
		subs = append(subs, p)
	}

	wsScheme := "ws"
	if target.Scheme == "https" || target.Scheme == "wss" {
		wsScheme = "wss"
	}
	wsTarget := url.URL{
		Scheme:   wsScheme,
		Host:     target.Host,
		Path:     upstreamPath,
		RawQuery: r.URL.RawQuery,
	}
	hdr := http.Header{}
	for k, vals := range extraHdr {
		for _, v := range vals {
			hdr.Add(k, v)
		}
	}
	if prefix != "" {
		hdr.Set("X-Forwarded-Prefix", prefix)
	}
	if instanceID != "" {
		hdr.Set("X-Nebu-Instance", instanceID)
	}
	if ua := r.Header.Get("User-Agent"); ua != "" {
		hdr.Set("User-Agent", ua)
	}

	dialer := websocket.Dialer{
		HandshakeTimeout: 15 * time.Second,
		Subprotocols:     subs,
		TLSClientConfig:  tlsCfg,
	}
	if tlsCfg == nil {
		dialer.NetDialContext = g.dial
	}
	up, resp, err := dialer.DialContext(ctx, wsTarget.String(), hdr)
	if err != nil {
		status := http.StatusBadGateway
		if resp != nil {
			status = resp.StatusCode
		}
		http.Error(w, "upstream websocket failed: "+err.Error(), status)
		return status, "dial_error"
	}
	defer up.Close()
	up.SetReadLimit(realtimeMaxEvent)

	var upgraderSubs []string
	if negotiated := up.Subprotocol(); negotiated != "" {
		upgraderSubs = []string{negotiated}
	}
	upgrader := websocket.Upgrader{
		Subprotocols: upgraderSubs,
		CheckOrigin:  func(req *http.Request) bool { return g.socketOrigin(req) },
	}
	down, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return http.StatusBadRequest, "upgrade_error"
	}
	defer down.Close()
	down.SetReadLimit(realtimeMaxEvent)

	sessID := "rpws_" + db.NewID()
	sess := &splicedSession{id: sessID, down: down, up: up}
	g.conversations.Store(sessID, sess)
	defer g.conversations.Delete(sessID)

	var wg sync.WaitGroup
	pipe := func(from, to *websocket.Conn) {
		defer wg.Done()
		for {
			msgType, data, rerr := from.ReadMessage()
			if rerr != nil {
				code, text := websocket.CloseNormalClosure, ""
				if ce, ok := rerr.(*websocket.CloseError); ok && ce.Code != websocket.CloseNoStatusReceived {
					code, text = ce.Code, ce.Text
				}
				_ = to.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, text), time.Now().Add(time.Second))
				_ = to.Close()
				return
			}
			_ = to.SetWriteDeadline(time.Now().Add(realtimeWrite))
			if werr := to.WriteMessage(msgType, data); werr != nil {
				_ = from.Close()
				return
			}
		}
	}
	wg.Add(2)
	go pipe(down, up)
	go pipe(up, down)
	wg.Wait()
	return http.StatusSwitchingProtocols, "stop"
}

func (g *Gateway) forwardRouteProxy(ctx context.Context, w http.ResponseWriter, r *http.Request, node, routeName string, who identity, reqID string, ghost bool, started time.Time) {
	if websocket.IsWebSocketUpgrade(r) {
		var (
			base   string
			hdr    http.Header
			tlsCfg *tls.Config
			err    error
		)
		if wsd, ok := g.peers.(PeerWebSocketDialer); ok {
			base, hdr, tlsCfg, err = wsd.DialWebSocket(ctx, node)
		} else {
			var hc *http.Client
			base, hc, err = g.peers.Dial(ctx, node)
			if err == nil && hc != nil {
				if tr, ok := hc.Transport.(*http.Transport); ok {
					tlsCfg = tr.TLSClientConfig
				}
			}
		}
		if err != nil {
			http.Error(w, fmt.Sprintf("peer serving %s unreachable: %v", routeName, err), http.StatusBadGateway)
			return
		}
		target, err := url.Parse(base)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if hdr == nil {
			hdr = http.Header{}
		}
		hdr.Set(EntryHeader, g.peers.Self())
		hdr.Set(OwnerHeader, who.owner)
		hdr.Set(CredentialOwnerHeader, who.credentialOwner())
		hdr.Set(requestcontrol.HeaderRequestID, reqID)
		hdr.Set(mesh.HopHeader, strconv.Itoa(1))
		if ghost {
			hdr.Set(GhostHeader, "1")
		}
		var (
			tr   *v1.Trace
			slot uint64
		)
		if !ghost && g.traces != nil {
			tr = &v1.Trace{
				Id:        db.NewID(),
				ClientApi: v1.ApiFlavor_API_FLAVOR_OPAQUE,
				Path:      r.URL.Path,
				Kind:      v1.TraceKind_TRACE_KIND_OTHER,
				Route:     routeName,
				Endpoint:  target.Host,
				StartedAt: timestamppb.New(started),
				Remote:    r.RemoteAddr,
				RequestId: reqID,
			}
			slot = g.traces.start(tr, who.owner)
		}
		status, detail := g.proxyRouteWebSocket(ctx, w, r, target, r.URL.Path, "", "", hdr, tlsCfg)
		if tr != nil {
			tr.Status = uint32(status)
			tr.Stop = detail
			g.traces.finish(tr, who.owner, slot)
		}
		return
	}

	base, hc, err := g.peers.Dial(ctx, node)
	if err != nil {
		http.Error(w, fmt.Sprintf("peer serving %s unreachable: %v", routeName, err), http.StatusBadGateway)
		return
	}
	target, err := url.Parse(base)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	target.Path, target.RawPath, target.RawQuery = r.URL.Path, r.URL.RawPath, r.URL.RawQuery
	outReq, err := http.NewRequestWithContext(ctx, r.Method, target.String(), r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	outReq.Header = r.Header.Clone()
	for _, k := range []string{"Authorization", "X-Api-Key", "Cookie", "Connection"} {
		outReq.Header.Del(k)
	}
	outReq.Header.Set(EntryHeader, g.peers.Self())
	outReq.Header.Set(OwnerHeader, who.owner)
	outReq.Header.Set(CredentialOwnerHeader, who.credentialOwner())
	outReq.Header.Set(requestcontrol.HeaderRequestID, reqID)
	outReq.Header.Set(mesh.HopHeader, strconv.Itoa(1))
	if ghost {
		outReq.Header.Set(GhostHeader, "1")
	}
	resp, err := hc.Transport.RoundTrip(outReq)
	if err != nil {
		http.Error(w, fmt.Sprintf("peer serving %s failed: %v", routeName, err), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status = code
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Write(p []byte) (int, error) {
	if !w.wrote {
		w.wrote = true
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusCaptureWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

